// Copyright (c) 2026, Choreo Labs LLC. (https://choreolabs.com).
//
// Choreo Labs licenses this file to you under the Apache License,
// Version 2.0 (the "License"); you may not use this file except
// in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

const gatewayPriceFile = `{
	"gpt-4.1": {"provider": "openai", "input_cost_per_token": 2e-06, "output_cost_per_token": 8e-06},
	"claude-sonnet-4-5": {"provider": "anthropic", "input_cost_per_token": 3e-06, "output_cost_per_token": 1.5e-05},
	"sample_spec": "not a model"
}`

func TestPricingService_SaveStoresSanitizedRowsForTheOrganization(t *testing.T) {
	var gotOU string
	var gotRows []models.ModelPrice
	repo := &repomocks.ModelPriceRepositoryMock{
		UpsertFunc: func(_ context.Context, ouID string, rows []models.ModelPrice) (repositories.PriceChanges, error) {
			gotOU, gotRows = ouID, rows
			return repositories.PriceChanges{Added: 1, Updated: 1}, nil
		},
	}

	saved, err := NewPricingService(repo).Save(context.Background(), "ou-wso2", []byte(gatewayPriceFile))

	require.NoError(t, err)
	assert.Equal(t, PricingSaved{Sent: 3, Skipped: 1, Added: 1, Updated: 1}, saved)
	assert.Equal(t, "ou-wso2", gotOU)
	require.Len(t, gotRows, 2)
	assert.Equal(t, "claude-sonnet-4-5", gotRows[0].Model)
	assert.Equal(t, "gpt-4.1", gotRows[1].Model)
	assert.Equal(t, "8.00", *gotRows[1].OutputPerMillion)
}

func TestPricingService_SaveRefusesAFileWithoutWritingAnything(t *testing.T) {
	repo := &repomocks.ModelPriceRepositoryMock{} // an unconfigured Upsert would panic

	saved, err := NewPricingService(repo).Save(context.Background(), "ou-wso2", []byte(`{"sample_spec": "not a model"}`))

	assert.ErrorIs(t, err, utils.ErrInvalidPricing)
	assert.Zero(t, saved.Added+saved.Updated)
	assert.Empty(t, repo.UpsertCalls())
}

func TestPricingService_SaveDoesNotMaskStorageFailureAsInvalidPricing(t *testing.T) {
	boom := errors.New("connection reset")
	repo := &repomocks.ModelPriceRepositoryMock{
		UpsertFunc: func(context.Context, string, []models.ModelPrice) (repositories.PriceChanges, error) {
			return repositories.PriceChanges{}, boom
		},
	}

	saved, err := NewPricingService(repo).Save(context.Background(), "ou-wso2", []byte(gatewayPriceFile))

	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, utils.ErrInvalidPricing)
	assert.Equal(t, 3, saved.Sent, "the audit record still says how many models the push held")
}

func catalogRepo(rows []models.ModelPrice, total int64, newest *time.Time, got *repositories.ModelPriceFilter) *repomocks.ModelPriceRepositoryMock {
	return &repomocks.ModelPriceRepositoryMock{
		ListFunc: func(_ context.Context, ouID string, f repositories.ModelPriceFilter) ([]models.ModelPrice, int64, error) {
			if got != nil {
				*got = f
			}
			return rows, total, nil
		},
		ProvidersFunc: func(context.Context, string) ([]string, error) { return []string{"anthropic", "openai"}, nil },
		NewestFunc:    func(context.Context, string) (*time.Time, error) { return newest, nil },
	}
}

func TestPricingService_CatalogShapesAPageWithNullsForMissingPrices(t *testing.T) {
	newest := time.Date(2026, time.November, 12, 8, 30, 0, 0, time.UTC)
	rows := []models.ModelPrice{
		{Model: "claude-sonnet-4-5", Provider: str("anthropic"), InputPerMillion: str("3.00"), OutputPerMillion: str("15.00"), CachedInputPerMillion: str("0.30")},
		{Model: "wso2-internal-embedder"},
	}
	var got repositories.ModelPriceFilter

	list, err := NewPricingService(catalogRepo(rows, 41, &newest, &got)).Catalog(context.Background(), "ou-wso2",
		PricingQuery{Search: "c", Provider: "anthropic", Sort: "provider", Limit: 2, Offset: 40})

	require.NoError(t, err)
	assert.Equal(t, repositories.ModelPriceFilter{Search: "c", Provider: "anthropic", ByProvider: true, Limit: 2, Offset: 40}, got)
	assert.Equal(t, newest, list.GetUpdatedAt())
	assert.Equal(t, []string{"anthropic", "openai"}, list.Providers)
	assert.Equal(t, int32(41), list.Total)
	assert.Equal(t, int32(2), list.Limit)
	assert.Equal(t, int32(40), list.Offset)
	require.Len(t, list.Models, 2)
	assert.Equal(t, "anthropic", list.Models[0].GetProvider())
	assert.Equal(t, "3.00", list.Models[0].GetInputPer1M())
	assert.Equal(t, "0.30", list.Models[0].GetCachedInputPer1M())
	body, err := json.Marshal(list.Models[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"model":"wso2-internal-embedder","provider":null,"inputPer1M":null,"outputPer1M":null,"cachedInputPer1M":null}`, string(body))
}

func TestPricingService_CatalogAppliesPageDefaultsAndBounds(t *testing.T) {
	for name, tt := range map[string]struct {
		in            PricingQuery
		limit, offset int
		byProvider    bool
	}{
		"defaults":         {PricingQuery{}, 50, 0, false},
		"limit capped":     {PricingQuery{Limit: 1000, Offset: -5}, 200, 0, false},
		"sort by model":    {PricingQuery{Sort: "model", Limit: 10}, 10, 0, false},
		"sort by provider": {PricingQuery{Sort: "provider"}, 50, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			var got repositories.ModelPriceFilter

			list, err := NewPricingService(catalogRepo(nil, 0, nil, &got)).Catalog(context.Background(), "ou-wso2", tt.in)

			require.NoError(t, err)
			assert.Equal(t, tt.limit, got.Limit)
			assert.Equal(t, tt.offset, got.Offset)
			assert.Equal(t, tt.byProvider, got.ByProvider)
			assert.Empty(t, list.Models)
			assert.NotNil(t, list.Models, "an empty page is [], not null")
			body, _ := json.Marshal(list)
			assert.Contains(t, string(body), `"updatedAt":null`, "an empty catalog has no update time")
		})
	}
}

func TestPricingService_CatalogWrapsRepositoryErrors(t *testing.T) {
	boom := errors.New("connection reset by peer")
	repo := catalogRepo(nil, 0, nil, nil)
	repo.ProvidersFunc = func(context.Context, string) ([]string, error) { return nil, boom }

	_, err := NewPricingService(repo).Catalog(context.Background(), "ou-wso2", PricingQuery{})

	assert.ErrorIs(t, err, boom)
}
