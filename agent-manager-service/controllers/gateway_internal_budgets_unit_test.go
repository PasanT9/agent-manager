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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/audit"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/services"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

var budgetGatewayIdentity = gatewayIdentity{ID: "0192f4c1-7777-7000-8000-000000000001", OUID: "ou-wso2"}

// stubBudgetGateways, stubResourceSync and stubPricing stand in for the services a gateway's
// requests reach.
type stubBudgetGateways struct {
	services.BudgetGatewayService
	list func(ouID, gatewayID string) ([]models.BudgetGatewayPayload, error)
}

func (s stubBudgetGateways) ForGateway(_ context.Context, ouID, gatewayID string) ([]models.BudgetGatewayPayload, error) {
	return s.list(ouID, gatewayID)
}

type stubResourceSync func(ouID, gatewayID string, req models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error)

func (s stubResourceSync) Sync(_ context.Context, gatewayID, ouID string, req models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error) {
	return s(ouID, gatewayID, req)
}

type stubPricing func(ouID string, body []byte) (services.PricingSaved, error)

func (s stubPricing) Catalog(context.Context, string, services.PricingQuery) (*spec.ModelPriceList, error) {
	return nil, errors.New("not used: a gateway only pushes prices")
}

func (s stubPricing) Save(_ context.Context, ouID string, body []byte) (services.PricingSaved, error) {
	return s(ouID, body)
}

func auditedRequest(method, target, body string) (*http.Request, *capturingRecorder) {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	recorder := &capturingRecorder{}
	return req.WithContext(audit.WithRecorder(req.Context(), recorder)), recorder
}

func TestGetBudgets(t *testing.T) {
	payload := models.BudgetGatewayPayload{BudgetID: "0192f4c1-1111-7000-8000-00000000000b", Budget: models.BudgetKind{Kind: "Budget"}}
	var askedOU, askedGateway string
	ctrl := &gatewayInternalController{budgetGateways: stubBudgetGateways{list: func(ouID, gatewayID string) ([]models.BudgetGatewayPayload, error) {
		askedOU, askedGateway = ouID, gatewayID
		return []models.BudgetGatewayPayload{payload}, nil
	}}}

	w := httptest.NewRecorder()
	ctrl.getBudgets(w, httptest.NewRequest(http.MethodGet, "/budgets", nil), budgetGatewayIdentity)

	require.Equal(t, http.StatusOK, w.Code)
	var got []models.BudgetGatewayPayload
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got, 1)
	assert.Equal(t, payload.BudgetID, got[0].BudgetID)
	assert.Equal(t, "ou-wso2", askedOU, "the organization comes from the gateway's token")
	assert.Equal(t, budgetGatewayIdentity.ID, askedGateway)
}

func TestGetBudgetsErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"a gateway that is gone is 404, which a gateway reads as budgets not supported", utils.ErrGatewayNotFound, http.StatusNotFound},
		{"a failure is 500 and says nothing of its cause", errors.New("pq: password authentication failed"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &gatewayInternalController{budgetGateways: stubBudgetGateways{list: func(string, string) ([]models.BudgetGatewayPayload, error) {
				return nil, tt.err
			}}}
			w := httptest.NewRecorder()
			ctrl.getBudgets(w, httptest.NewRequest(http.MethodGet, "/budgets", nil), budgetGatewayIdentity)

			assert.Equal(t, tt.want, w.Code)
			assert.NotContains(t, w.Body.String(), "password")
		})
	}
}

func TestSyncGatewayResources(t *testing.T) {
	var got models.GatewayResourcesRequest
	var gotOU, gotGateway string
	ctrl := &gatewayInternalController{resourceSync: stubResourceSync(func(ouID, gatewayID string, req models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error) {
		gotOU, gotGateway, got = ouID, gatewayID, req
		return &models.GatewayResourcesResponse{
			Total: 2, Success: 1, Failed: 1,
			Resources: map[string]models.GatewayResourceResult{
				"dp-1": {ID: "0192f4c1-8888-7000-8000-000000000001", Status: models.GatewayResourceStatusSynced},
				"dp-2": {Status: models.GatewayResourceStatusFailed, Error: models.GatewayResourceErrBudgetAlreadyExists},
			},
		}, nil
	})}
	body := `{"complete": true, "resources": [
		{"dpid": "dp-1", "configuration": {"kind": "Budget", "metadata": {"name": "shop-weekly"}}, "createdAt": "2026-06-03T10:00:00Z", "updatedAt": "2026-06-03T10:00:00Z"},
		{"dpid": "dp-2", "configuration": {"kind": "Budget", "metadata": {"name": "finance-monthly"}}}], "deleted": []}`
	req, recorder := auditedRequest(http.MethodPost, "/gateways/"+budgetGatewayIdentity.ID+"/resources", body)

	w := httptest.NewRecorder()
	ctrl.syncGatewayResources(w, req, budgetGatewayIdentity)

	require.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"total": 2, "success": 1, "failed": 1, "resources": {
		"dp-1": {"id": "0192f4c1-8888-7000-8000-000000000001", "status": "synced"},
		"dp-2": {"status": "failed", "error": "BUDGET_ALREADY_EXISTS"}}}`, w.Body.String())
	assert.Equal(t, "ou-wso2", gotOU)
	assert.Equal(t, budgetGatewayIdentity.ID, gotGateway)
	assert.True(t, got.Complete)
	require.Len(t, got.Resources, 2)
	assert.JSONEq(t, `{"kind": "Budget", "metadata": {"name": "shop-weekly"}}`, string(got.Resources[0].Configuration))

	require.Len(t, recorder.events, 1)
	e := recorder.events[0]
	assert.Equal(t, audit.ActionGatewaySyncResources, e.Action)
	assert.Equal(t, audit.SurfaceInternal, e.Surface)
	assert.Equal(t, audit.ActorGateway, e.ActorType)
	assert.Equal(t, budgetGatewayIdentity.ID, e.ActorID)
	assert.Equal(t, "ou-wso2", e.OUID)
	assert.Equal(t, audit.OutcomeSuccess, e.Outcome)
	assert.EqualValues(t, 2, e.Details["resourceCount"])
	assert.EqualValues(t, 1, e.Details["failedCount"])
	assert.Len(t, e.Details, 2, "counts only: no resource body, budget name or gateway key")
}

func TestSyncGatewayResourcesRefusals(t *testing.T) {
	called := false
	ctrl := &gatewayInternalController{resourceSync: stubResourceSync(func(string, string, models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error) {
		called = true
		return nil, nil //nolint:nilnil // never reached
	})}
	tooLarge := `{"resources": [{"dpid": "dp-1", "configuration": "` + strings.Repeat("a", maxGatewayResourcesBytes) + `"}]}`

	for name, tt := range map[string]struct {
		body string
		want int
	}{
		"not JSON":          {"{", http.StatusBadRequest},
		"over 8 MiB":        {tooLarge, http.StatusRequestEntityTooLarge},
		"wrong field types": {`{"resources": "many"}`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			req, recorder := auditedRequest(http.MethodPost, "/", tt.body)
			w := httptest.NewRecorder()
			ctrl.syncGatewayResources(w, req, budgetGatewayIdentity)

			assert.Equal(t, tt.want, w.Code)
			assert.Empty(t, recorder.events, "nothing was applied, so nothing is recorded as a sync")
		})
	}
	assert.False(t, called)
}

func TestSyncGatewayResourcesServiceErrors(t *testing.T) {
	tests := []struct {
		name string
		resp *models.GatewayResourcesResponse
		err  error
		want int
	}{
		{"a gateway of another organization is 404", nil, utils.ErrGatewayNotFound, http.StatusNotFound},
		{"a storage failure is 500, with what was done counted", &models.GatewayResourcesResponse{Failed: 3}, errors.New("deadlock detected"), http.StatusInternalServerError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &gatewayInternalController{resourceSync: stubResourceSync(func(string, string, models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error) {
				return tt.resp, tt.err
			})}
			req, recorder := auditedRequest(http.MethodPost, "/", `{"resources": []}`)
			w := httptest.NewRecorder()
			ctrl.syncGatewayResources(w, req, budgetGatewayIdentity)

			assert.Equal(t, tt.want, w.Code)
			require.Len(t, recorder.events, 1)
			assert.Equal(t, audit.OutcomeFailure, recorder.events[0].Outcome)
			assert.NotContains(t, w.Body.String(), "deadlock")
		})
	}
}

func TestPushPricing(t *testing.T) {
	var gotOU string
	var gotBody []byte
	ctrl := &gatewayInternalController{pricing: stubPricing(func(ouID string, body []byte) (services.PricingSaved, error) {
		gotOU, gotBody = ouID, body
		return services.PricingSaved{Sent: 2, Skipped: 1, Added: 1, Updated: 1}, nil
	})}
	file := `{"gpt-4.1": {"provider": "openai", "input_cost_per_token": 2e-06}}`
	req, recorder := auditedRequest(http.MethodPost, "/gateways/"+budgetGatewayIdentity.ID+"/pricing", file)

	w := httptest.NewRecorder()
	ctrl.pushPricing(w, req, budgetGatewayIdentity)

	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
	assert.Equal(t, "ou-wso2", gotOU)
	assert.Equal(t, file, string(gotBody))
	require.Len(t, recorder.events, 1)
	e := recorder.events[0]
	assert.Equal(t, audit.ActionGatewayPushPricing, e.Action)
	assert.EqualValues(t, 2, e.Details["modelCount"])
	assert.EqualValues(t, 1, e.Details["addedCount"])
	assert.EqualValues(t, 1, e.Details["updatedCount"])
	assert.Len(t, e.Details, 3, "counts only: no price file content")
}

func TestPushPricingRefusals(t *testing.T) {
	t.Run("a file the service refuses is 400 INVALID_PRICING and is recorded", func(t *testing.T) {
		ctrl := &gatewayInternalController{pricing: stubPricing(func(string, []byte) (services.PricingSaved, error) {
			return services.PricingSaved{Sent: 4}, errors.Join(utils.ErrInvalidPricing, errors.New("the price file has no usable model"))
		})}
		req, recorder := auditedRequest(http.MethodPost, "/", `{"sample_spec": "docs"}`)
		w := httptest.NewRecorder()
		ctrl.pushPricing(w, req, budgetGatewayIdentity)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var body struct {
			Code string `json:"code"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, utils.ErrCodeInvalidPricing, body.Code)
		require.Len(t, recorder.events, 1, "audited even when refused")
		assert.Equal(t, audit.OutcomeFailure, recorder.events[0].Outcome)
		assert.EqualValues(t, 4, recorder.events[0].Details["modelCount"])
	})
	t.Run("over 2 MiB is 413, never read by the service, and is recorded", func(t *testing.T) {
		ctrl := &gatewayInternalController{pricing: stubPricing(func(string, []byte) (services.PricingSaved, error) {
			require.Fail(t, "an oversized file must not reach the service")
			return services.PricingSaved{}, nil
		})}
		req, recorder := auditedRequest(http.MethodPost, "/", `{"m": "`+strings.Repeat("a", services.PricingMaxBodyBytes)+`"}`)
		w := httptest.NewRecorder()
		ctrl.pushPricing(w, req, budgetGatewayIdentity)

		assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		assert.Len(t, recorder.events, 1)
	})
	t.Run("a storage failure is 500", func(t *testing.T) {
		ctrl := &gatewayInternalController{pricing: stubPricing(func(string, []byte) (services.PricingSaved, error) {
			return services.PricingSaved{}, errors.New("connection reset")
		})}
		req, _ := auditedRequest(http.MethodPost, "/", `{"m": {}}`)
		w := httptest.NewRecorder()
		ctrl.pushPricing(w, req, budgetGatewayIdentity)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.NotContains(t, w.Body.String(), "connection reset")
	})
}

// gatewayWithKey is a controller whose gateway service accepts one key, for the gateway the key
// belongs to.
func gatewayWithKey(t *testing.T) (*gatewayInternalController, string, *models.Gateway) {
	t.Helper()
	gateway := &models.Gateway{UUID: uuid.MustParse(budgetGatewayIdentity.ID), OUID: "ou-wso2"}
	prefix := uuid.NewString()
	key := prefix + "-c2VjcmV0LXJhbmRvbS1wYXJ0"
	salt := []byte("0123456789abcdef0123456789abcdef")
	sum := sha256.Sum256(append([]byte(key), salt...))
	repo := &repomocks.GatewayRepositoryMock{
		GetActiveTokenByPrefixFunc: func(_ context.Context, p string) (*models.GatewayToken, error) {
			return &models.GatewayToken{
				UUID: uuid.New(), GatewayUUID: gateway.UUID, TokenPrefix: p, Status: "active",
				TokenHash: hex.EncodeToString(sum[:]), Salt: hex.EncodeToString(salt),
			}, nil
		},
		GetByUUIDFunc: func(string) (*models.Gateway, error) { return gateway, nil },
	}
	return &gatewayInternalController{gatewayService: services.NewPlatformGatewayService(repo, nil)}, key, gateway
}

func TestGatewayPushRoutesRefuseAKeyOfAnotherGateway(t *testing.T) {
	ctrl, key, _ := gatewayWithKey(t)
	ctrl.resourceSync = stubResourceSync(func(string, string, models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error) {
		require.Fail(t, "a push for another gateway must not be applied")
		return nil, nil //nolint:nilnil // never reached
	})
	ctrl.pricing = stubPricing(func(string, []byte) (services.PricingSaved, error) {
		require.Fail(t, "a push for another gateway must not be applied")
		return services.PricingSaved{}, nil
	})
	otherGateway := uuid.NewString()

	for name, handle := range map[string]http.HandlerFunc{"resources": ctrl.SyncGatewayResources, "pricing": ctrl.PushPricing} {
		t.Run(name, func(t *testing.T) {
			req, _ := auditedRequest(http.MethodPost, "/gateways/"+otherGateway+"/"+name, "{}")
			req.SetPathValue("gatewayId", otherGateway)
			req.Header.Set("api-key", key)
			w := httptest.NewRecorder()

			handle(w, req)

			assert.Equal(t, http.StatusForbidden, w.Code)
		})
	}
}

func TestGatewayPushRoutesNeedAValidKey(t *testing.T) {
	ctrl, key, gateway := gatewayWithKey(t)
	ctrl.pricing = stubPricing(func(string, []byte) (services.PricingSaved, error) {
		return services.PricingSaved{Sent: 1, Added: 1}, nil
	})
	post := func(apiKey string) int {
		req, _ := auditedRequest(http.MethodPost, "/gateways/"+gateway.UUID.String()+"/pricing", `{"gpt-4.1": {}}`)
		req.SetPathValue("gatewayId", gateway.UUID.String())
		if apiKey != "" {
			req.Header.Set("api-key", apiKey)
		}
		w := httptest.NewRecorder()
		ctrl.PushPricing(w, req)
		return w.Code
	}

	assert.Equal(t, http.StatusUnauthorized, post(""))
	assert.Equal(t, http.StatusUnauthorized, post(strings.Replace(key, "c2Vj", "XXXX", 1)))
	assert.Equal(t, http.StatusNoContent, post(key))
}

func TestGetBudgetsRouteNeedsAKey(t *testing.T) {
	ctrl, _, _ := gatewayWithKey(t)
	w := httptest.NewRecorder()

	ctrl.GetBudgets(w, httptest.NewRequest(http.MethodGet, "/budgets", bytes.NewReader(nil)))

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
