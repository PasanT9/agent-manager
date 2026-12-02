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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/middleware"
	"github.com/wso2/agent-manager/agent-manager-service/services"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

type stubCosts func(ctx context.Context, ouID, org, groupBy string, filters []string) (*spec.CostReport, error)

func (s stubCosts) Costs(ctx context.Context, ouID, org, groupBy string, filters []string) (*spec.CostReport, error) {
	return s(ctx, ouID, org, groupBy, filters)
}

func costRequest(target string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	return r.WithContext(middleware.WithResolvedOrg(r.Context(), middleware.ResolvedOrg{OuHandle: "wso2", OUID: "ou-wso2"}))
}

func TestCostController_GetCostsPassesTheQueryAndTheCallersOrganization(t *testing.T) {
	var gotOU, gotOrg, gotGroup string
	var gotFilters []string
	c := NewCostController(stubCosts(func(_ context.Context, ouID, org, groupBy string, filters []string) (*spec.CostReport, error) {
		gotOU, gotOrg, gotGroup, gotFilters = ouID, org, groupBy, filters
		return spec.NewCostReport([]spec.CostByGroup{}), nil
	}))
	w := httptest.NewRecorder()

	c.GetCosts(w, costRequest("/orgs/wso2/costs?groupBy=agent&filter=project:customer-support&filter=model:gpt-4o,gpt-4o-mini"))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "ou-wso2", gotOU)
	assert.Equal(t, "wso2", gotOrg, "the organization handle comes from the request")
	assert.Equal(t, "agent", gotGroup)
	assert.Equal(t, []string{"project:customer-support", "model:gpt-4o,gpt-4o-mini"}, gotFilters)
	assert.JSONEq(t, `{"costByGroup": []}`, w.Body.String())
}

func TestCostController_GetCostsMapsARefusalToAValidationError(t *testing.T) {
	c := NewCostController(stubCosts(func(context.Context, string, string, string, []string) (*spec.CostReport, error) {
		return nil, &services.BudgetError{Code: utils.ErrCodeValidation, Field: "groupBy", Message: "Group by must be one of organization, project."}
	}))
	w := httptest.NewRecorder()

	c.GetCosts(w, costRequest("/orgs/wso2/costs?groupBy=team"))

	require.Equal(t, http.StatusBadRequest, w.Code)
	body := errorBody(t, w)
	assert.Equal(t, utils.ErrCodeValidation, body.Code)
	assert.Equal(t, "groupBy", body.AdditionalData["field"])
}

func TestCostController_GetCostsHidesUnexpectedErrors(t *testing.T) {
	c := NewCostController(stubCosts(func(context.Context, string, string, string, []string) (*spec.CostReport, error) {
		return nil, errors.New("pq: connection refused")
	}))
	w := httptest.NewRecorder()

	c.GetCosts(w, costRequest("/orgs/wso2/costs"))

	require.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "connection refused")
}
