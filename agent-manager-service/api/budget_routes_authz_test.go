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

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/wso2/agent-manager/agent-manager-service/audit"
	"github.com/wso2/agent-manager/agent-manager-service/middleware"
	"github.com/wso2/agent-manager/agent-manager-service/middleware/jwtassertion"
	"github.com/wso2/agent-manager/agent-manager-service/rbac"
)

// costStub answers 204 for every handler, so a request that passes the permission check is
// told apart from one that is refused with 403.
type costStub struct{}

func (costStub) handle(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func (s costStub) CreateBudget(w http.ResponseWriter, r *http.Request)   { s.handle(w, r) }
func (s costStub) ImportBudgets(w http.ResponseWriter, r *http.Request)  { s.handle(w, r) }
func (s costStub) ListBudgets(w http.ResponseWriter, r *http.Request)    { s.handle(w, r) }
func (s costStub) GetBudget(w http.ResponseWriter, r *http.Request)      { s.handle(w, r) }
func (s costStub) GetBudgetUsage(w http.ResponseWriter, r *http.Request) { s.handle(w, r) }
func (s costStub) UpdateBudget(w http.ResponseWriter, r *http.Request)   { s.handle(w, r) }
func (s costStub) DeleteBudget(w http.ResponseWriter, r *http.Request)   { s.handle(w, r) }
func (s costStub) GetCosts(w http.ResponseWriter, r *http.Request)       { s.handle(w, r) }
func (s costStub) GetPricing(w http.ResponseWriter, r *http.Request)     { s.handle(w, r) }

// TestBudgetCostAndPricingRoutes_RequireTheirPermission serves the budget, cost and pricing routes
// through the real RouteRegistrar and checks each against principals holding one cost permission.
// A principal with costs:read only can read; it cannot create, update, import or delete. One with
// costs:write but not costs:delete cannot delete.
func TestBudgetCostAndPricingRoutes_RequireTheirPermission(t *testing.T) {
	mux := http.NewServeMux()
	rr := middleware.NewRouteRegistrar(mux, nil, audit.NewNoopRecorder())
	stub := costStub{}
	registerBudgetRoutes(rr, stub)
	registerCostRoutes(rr, stub)
	registerPricingRoutes(rr, stub)

	tests := []struct {
		name    string
		method  string
		path    string
		allowed map[rbac.Permission]bool
	}{
		{"list budgets", http.MethodGet, "/orgs/acme/budgets", map[rbac.Permission]bool{rbac.CostsRead: true}},
		{"get budget", http.MethodGet, "/orgs/acme/budgets/api-platform-openai", map[rbac.Permission]bool{rbac.CostsRead: true}},
		{"budget usage", http.MethodGet, "/orgs/acme/budgets/api-platform-openai/usage", map[rbac.Permission]bool{rbac.CostsRead: true}},
		{"costs", http.MethodGet, "/orgs/acme/costs", map[rbac.Permission]bool{rbac.CostsRead: true}},
		{"pricing", http.MethodGet, "/orgs/acme/pricing", map[rbac.Permission]bool{rbac.CostsRead: true}},
		{"create budget", http.MethodPost, "/orgs/acme/budgets", map[rbac.Permission]bool{rbac.CostsWrite: true}},
		{"import budgets", http.MethodPost, "/orgs/acme/budgets/import", map[rbac.Permission]bool{rbac.CostsWrite: true}},
		{"update budget", http.MethodPut, "/orgs/acme/budgets/api-platform-openai", map[rbac.Permission]bool{rbac.CostsWrite: true}},
		{"delete budget", http.MethodDelete, "/orgs/acme/budgets/api-platform-openai", map[rbac.Permission]bool{rbac.CostsDelete: true}},
	}
	principals := []rbac.Permission{rbac.CostsRead, rbac.CostsWrite, rbac.CostsDelete}

	for _, tt := range tests {
		for _, held := range principals {
			t.Run(tt.name+" with only "+string(held), func(t *testing.T) {
				req := httptest.NewRequest(tt.method, tt.path, nil)
				req = req.WithContext(jwtassertion.ContextWithTokenClaimsAndScope(req.Context(), &jwtassertion.TokenClaims{
					Sub: "user-a", OuId: "ou-1", OuHandle: "acme", Scope: held.Scope(),
				}))
				rec := httptest.NewRecorder()

				mux.ServeHTTP(rec, req)

				if tt.allowed[held] {
					assert.Equal(t, http.StatusNoContent, rec.Code, "body: %s", rec.Body.String())
				} else {
					assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
				}
			})
		}
	}
}
