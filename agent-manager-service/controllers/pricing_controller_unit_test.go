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

package controllers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/services"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

type stubCatalog func(ouID string, q services.PricingQuery) (*spec.ModelPriceList, error)

func (s stubCatalog) Save(context.Context, string, []byte) (services.PricingSaved, error) {
	return services.PricingSaved{}, errors.New("not used: the catalog is read-only here")
}

func (s stubCatalog) Catalog(_ context.Context, ouID string, q services.PricingQuery) (*spec.ModelPriceList, error) {
	return s(ouID, q)
}

func TestPricingController_GetPricingPassesTheQueryToTheService(t *testing.T) {
	var gotOU string
	var got services.PricingQuery
	c := NewPricingController(stubCatalog(func(ouID string, q services.PricingQuery) (*spec.ModelPriceList, error) {
		gotOU, got = ouID, q
		return spec.NewModelPriceList([]string{"anthropic", "openai"}, 0, 10, 20, []spec.ModelPrice{}), nil
	}))
	w := httptest.NewRecorder()

	c.GetPricing(w, costRequest("/orgs/wso2/pricing?search=GPT&provider=openai&sort=provider&limit=10&offset=20"))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "ou-wso2", gotOU)
	assert.Equal(t, services.PricingQuery{Search: "GPT", Provider: "openai", Sort: "provider", Limit: 10, Offset: 20}, got)
}

func TestPricingController_GetPricingRejectsABadQuery(t *testing.T) {
	c := NewPricingController(stubCatalog(func(string, services.PricingQuery) (*spec.ModelPriceList, error) {
		t.Fatal("the service must not be called for a bad query")
		return nil, nil //nolint:nilnil // unreachable
	}))
	for name, query := range map[string]string{
		"search too long":   "search=" + strings.Repeat("m", 256),
		"provider too long": "provider=" + strings.Repeat("p", 65),
		"unknown sort":      "sort=price",
		"search with NUL":   "search=gpt%00",
		"provider with NUL": "provider=open%00ai",
		"limit not a whole": "limit=ten",
		"limit zero":        "limit=0",
		"limit above 200":   "limit=201",
		"negative offset":   "offset=-1",
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()

			c.GetPricing(w, costRequest("/orgs/wso2/pricing?"+query))

			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, utils.ErrCodeValidation, errorBody(t, w).Code)
		})
	}
}

func TestPricingController_GetPricingHidesUnexpectedErrors(t *testing.T) {
	c := NewPricingController(stubCatalog(func(string, services.PricingQuery) (*spec.ModelPriceList, error) {
		return nil, errors.New("pq: connection refused")
	}))
	w := httptest.NewRecorder()

	c.GetPricing(w, costRequest("/orgs/wso2/pricing"))

	require.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "connection refused")
}

// TestPricingController_GetPricingTooLongMessage answers with a generic message and nothing else,
// whichever of search and provider is too long.
func TestPricingController_GetPricingTooLongMessage(t *testing.T) {
	c := NewPricingController(stubCatalog(func(string, services.PricingQuery) (*spec.ModelPriceList, error) {
		t.Fatal("the service must not be called for a bad query")
		return nil, nil //nolint:nilnil // unreachable
	}))
	for _, query := range []string{"search=" + strings.Repeat("m", 256), "provider=" + strings.Repeat("p", 65)} {
		w := httptest.NewRecorder()

		c.GetPricing(w, costRequest("/orgs/wso2/pricing?"+query))

		require.Equal(t, http.StatusBadRequest, w.Code)
		body := errorBody(t, w)
		assert.Equal(t, "Query is invalid", body.Message)
		assert.Nil(t, body.Reason)
	}
}
