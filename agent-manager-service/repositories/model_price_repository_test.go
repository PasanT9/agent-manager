//go:build integration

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

package repositories

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/models"
)

func priceTestOrg(t *testing.T) string {
	t.Helper()
	ouID := "ou-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		assert.NoError(t, db.GetDB().Where("ou_id = ?", ouID).Delete(&models.ModelPrice{}).Error)
	})
	return ouID
}

func price(model, provider, input, output string) models.ModelPrice {
	p := models.ModelPrice{Model: model, InputPerMillion: strPtr(input), OutputPerMillion: strPtr(output)}
	if provider != "" {
		p.Provider = strPtr(provider)
	}
	return p
}

// One catalog per organization: a push adds new models, replaces a changed price, writes nothing for
// an identical one and keeps the models it does not list.
func TestModelPriceRepository_UpsertCatalog(t *testing.T) {
	ctx := context.Background()
	repo := NewModelPriceRepository(db.GetDB())
	ouID := priceTestOrg(t)

	changes, err := repo.Upsert(ctx, ouID, []models.ModelPrice{
		price("gpt-4.1", "openai", "2.00", "8.00"), price("claude-sonnet-4", "anthropic", "3.00", "15.00"),
	})
	require.NoError(t, err)
	assert.Equal(t, PriceChanges{Added: 2}, changes)
	first, err := repo.Newest(ctx, ouID)
	require.NoError(t, err)
	require.NotNil(t, first)

	changes, err = repo.Upsert(ctx, ouID, []models.ModelPrice{
		price("gpt-4.1", "openai", "2.00", "8.00"), // identical
		price("claude-sonnet-4", "anthropic", "3.00", "16.00"),
		price("gpt-4.1-mini", "openai", "0.40", "1.60"),
	})
	require.NoError(t, err)
	assert.Equal(t, PriceChanges{Added: 1, Updated: 1}, changes, "an identical price is neither added nor updated")

	rows, total, err := repo.List(ctx, ouID, ModelPriceFilter{})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, rows, 3)
	assert.Equal(t, "claude-sonnet-4", rows[0].Model)
	assert.Equal(t, "16.00", *rows[0].OutputPerMillion, "the last push of a model wins")
	assert.Nil(t, rows[0].CachedInputPerMillion)

	newest, err := repo.Newest(ctx, ouID)
	require.NoError(t, err)
	assert.False(t, newest.Before(*first))
}

func TestModelPriceRepository_ListFiltersAndOrders(t *testing.T) {
	ctx := context.Background()
	repo := NewModelPriceRepository(db.GetDB())
	ouID, otherOU := priceTestOrg(t), priceTestOrg(t)
	_, err := repo.Upsert(ctx, ouID, []models.ModelPrice{
		price("gpt-4.1", "openai", "2.00", "8.00"), price("gpt-4.1-mini", "openai", "0.40", "1.60"),
		price("claude-sonnet-4", "anthropic", "3.00", "15.00"), price("sonar", "", "1.00", "1.00"),
	})
	require.NoError(t, err)
	_, err = repo.Upsert(ctx, otherOU, []models.ModelPrice{price("gpt-4.1", "azure", "2.00", "8.00")})
	require.NoError(t, err)

	names := func(f ModelPriceFilter) []string {
		rows, _, err := repo.List(ctx, ouID, f)
		require.NoError(t, err)
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Model)
		}
		return out
	}
	assert.Equal(t, []string{"gpt-4.1", "gpt-4.1-mini"}, names(ModelPriceFilter{Search: "GPT"}), "search is case-insensitive")
	assert.Equal(t, []string{"claude-sonnet-4"}, names(ModelPriceFilter{Provider: "anthropic"}))
	assert.Equal(t, []string{"claude-sonnet-4", "gpt-4.1", "gpt-4.1-mini", "sonar"},
		names(ModelPriceFilter{ByProvider: true}), "providers A to Z, models without one last")
	assert.Equal(t, []string{"gpt-4.1-mini"}, names(ModelPriceFilter{Search: "gpt", Limit: 1, Offset: 1}))
	assert.Empty(t, names(ModelPriceFilter{Search: "50%_off"}), "LIKE wildcards in a search are literal")

	providers, err := repo.Providers(ctx, ouID)
	require.NoError(t, err)
	assert.Equal(t, []string{"anthropic", "openai"}, providers, "another organization's providers are not listed")
}
