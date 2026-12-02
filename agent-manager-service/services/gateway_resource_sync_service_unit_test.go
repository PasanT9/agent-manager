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
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

var syncGateway = &models.Gateway{
	UUID: uuid.MustParse("0192f4c1-2222-7000-8000-000000000001"), OUID: "ou-wso2", GatewayFunctionalityType: models.GatewayRoleEgress,
}

// resourceSyncFixture is a resource sync service over an in-memory budget store.
type resourceSyncFixture struct {
	svc     GatewayResourceSyncService
	stored  map[string]*models.Budget
	calls   []string // delete, save:<name>
	lookups int
}

func newResourceSyncFixture(t *testing.T) *resourceSyncFixture {
	t.Helper()
	f := &resourceSyncFixture{stored: map[string]*models.Budget{}}
	budgetRepo := &repomocks.BudgetRepositoryMock{
		SaveForGatewayFunc: func(_ context.Context, b *models.Budget) (bool, error) {
			f.calls = append(f.calls, "save:"+b.Name)
			if old, taken := f.stored[b.Name]; taken && old.Origin != models.BudgetOriginGateway {
				return false, nil // a control-plane budget holds the name
			}
			b.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(b.Name))
			c := *b
			f.stored[b.Name] = &c
			return true, nil
		},
		DeleteGatewayBudgetsFunc: func(_ context.Context, _ string, names []string) error {
			f.calls = append(f.calls, "delete")
			for _, n := range names {
				if old, ok := f.stored[n]; ok && old.Origin == models.BudgetOriginGateway {
					delete(f.stored, n)
				}
			}
			return nil
		},
	}
	gatewayRepo := &repomocks.GatewayRepositoryMock{
		GetByUUIDFunc: func(id string) (*models.Gateway, error) {
			if id == syncGateway.UUID.String() {
				return syncGateway, nil
			}
			return nil, gorm.ErrRecordNotFound
		},
	}
	handle := func(context.Context, string) (string, error) { f.lookups++; return "wso2", nil }
	f.svc = NewGatewayResourceSyncService(gatewayRepo, budgetRepo, handle)
	return f
}

func budgetDoc(name string, extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"apiVersion": "ai-control-plane.choreolabs.com/v1", "kind": "Budget",
		"metadata": {"name": %q%s},
		"spec": {"limit": {"amount": "250", "period": "week", "action": "allow"}, "filters": [{"type": "project", "id": "online-shop"}]}}`, name, extra))
}

func item(dpid string, doc json.RawMessage) models.GatewayResourceItem {
	return models.GatewayResourceItem{DPID: dpid, Configuration: doc}
}

func (f *resourceSyncFixture) sync(t *testing.T, req models.GatewayResourcesRequest) *models.GatewayResourcesResponse {
	t.Helper()
	resp, err := f.svc.Sync(context.Background(), syncGateway.UUID.String(), "ou-wso2", req)
	require.NoError(t, err)
	return resp
}

func TestGatewayResourceSync_StoresGatewayBudgetsWithDefaults(t *testing.T) {
	f := newResourceSyncFixture(t)

	resp := f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{
		item("dp-1", budgetDoc("shop-weekly", `, "labels": ["finops"], "annotations": {"gateway.api-platform.wso2.com/org-id": "wso2"}`)),
	}})

	assert.Equal(t, 1, resp.Total)
	assert.Equal(t, 1, resp.Success)
	assert.Zero(t, resp.Failed)
	got := resp.Resources["dp-1"]
	assert.Equal(t, models.GatewayResourceStatusSynced, got.Status)
	assert.Equal(t, f.stored["shop-weekly"].ID.String(), got.ID)

	b := f.stored["shop-weekly"]
	assert.Equal(t, models.BudgetOriginGateway, b.Origin)
	assert.Equal(t, "ou-wso2", b.OUID, "the gateway's organization")
	assert.Empty(t, b.CreatedBy)
	assert.Equal(t, "shop-weekly", b.Configuration.DisplayName, "a gateway budget has no display name: its name is shown")
	assert.Equal(t, models.BudgetStatusActive, b.Configuration.Status)
	assert.Equal(t, []string{"finops"}, b.Configuration.Labels)
	assert.Equal(t, "250", b.Configuration.Limit.Amount)
	assert.Equal(t, []models.BudgetFilter{{Type: "project", ID: strPtr("online-shop")}}, b.Configuration.Filters, "filters are kept as the gateway sent them")
	assert.NotNil(t, b.Configuration.Exemptions)
	assert.Empty(t, b.Configuration.Exemptions)
}

func TestGatewayResourceSync_DeletionsThenSaves_ACompletePushRemovesNothing(t *testing.T) {
	f := newResourceSyncFixture(t)
	f.stored["old-daily"] = &models.Budget{Name: "old-daily", Origin: models.BudgetOriginGateway}
	f.stored["unlisted"] = &models.Budget{Name: "unlisted", Origin: models.BudgetOriginGateway}

	resp := f.sync(t, models.GatewayResourcesRequest{
		Complete:  true,
		Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", "")), item("dp-2", budgetDoc("support-weekly", ""))},
		Deleted:   []models.GatewayResourceItem{item("dp-0", budgetDoc("old-daily", ""))},
	})

	assert.Equal(t, []string{"delete", "save:shop-weekly", "save:support-weekly"}, f.calls,
		"which gateway made a budget is not kept, so a complete push has nothing to remove")
	assert.Equal(t, 3, resp.Total)
	assert.Equal(t, 3, resp.Success)
	assert.Empty(t, resp.Resources["dp-0"].ID, "a deletion has no control-plane id")
	assert.Equal(t, models.GatewayResourceStatusSynced, resp.Resources["dp-0"].Status)
	assert.NotContains(t, f.stored, "old-daily")
	assert.Contains(t, f.stored, "unlisted", "a budget the push does not list stays")
}

// Any gateway's push replaces a gateway-made budget of that name; a control-plane budget holding
// the name refuses it.
func TestGatewayResourceSync_AnyGatewayReplacesAGatewayBudget(t *testing.T) {
	f := newResourceSyncFixture(t)
	f.stored["edge-daily"] = &models.Budget{Name: "edge-daily", Origin: models.BudgetOriginGateway}
	f.stored["central"] = &models.Budget{Name: "central", Origin: models.BudgetOriginControlPlane}

	resp := f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{
		item("dp-1", budgetDoc("edge-daily", "")), item("dp-2", budgetDoc("central", "")),
	}})

	assert.Equal(t, models.GatewayResourceStatusSynced, resp.Resources["dp-1"].Status)
	assert.Equal(t, "250", f.stored["edge-daily"].Configuration.Limit.Amount, "the push replaced it")
	assert.Equal(t, models.GatewayResourceErrBudgetAlreadyExists, resp.Resources["dp-2"].Error)
	assert.Equal(t, models.BudgetOriginControlPlane, f.stored["central"].Origin)
}

func TestGatewayResourceSync_AnIncompletePushRemovesNothingElse(t *testing.T) {
	f := newResourceSyncFixture(t)

	f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", ""))}})

	assert.Equal(t, []string{"save:shop-weekly"}, f.calls)
}

func TestGatewayResourceSync_ItemErrorsAreReportedPerResource(t *testing.T) {
	f := newResourceSyncFixture(t)
	f.stored["finance-monthly"] = &models.Budget{Name: "finance-monthly", Origin: models.BudgetOriginControlPlane}

	resp := f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{
		item("", budgetDoc("no-dpid", "")),
		item("dp-json", json.RawMessage(`{"kind": "Budget"`)),
		item("dp-kind", json.RawMessage(`{"kind": "RestApi", "metadata": {"name": "petstore"}}`)),
		item("dp-noname", json.RawMessage(`{"kind": "Budget", "metadata": {}}`)),
		item("dp-longname", budgetDoc(strings.Repeat("a", maxResourceNameLength+1), "")),
		item("dp-pattern", budgetDoc("Support_Budget", "")),
		item("dp-org", budgetDoc("other-org", `, "annotations": {"gateway.api-platform.wso2.com/org-id": "acme"}`)),
		item("dp-ok", budgetDoc("shop-weekly", "")),
		item("dp-dup", budgetDoc("shop-weekly", "")),
		item("dp-taken", budgetDoc("finance-monthly", "")),
	}})

	assert.Equal(t, 10, resp.Total)
	assert.Equal(t, 1, resp.Success)
	assert.Equal(t, 9, resp.Failed)
	reasons := map[string]string{}
	for dpid, r := range resp.Resources {
		if r.Status == models.GatewayResourceStatusFailed {
			reasons[dpid] = r.Error
		}
	}
	assert.Equal(t, map[string]string{
		"":            models.GatewayResourceErrInvalid,
		"dp-json":     models.GatewayResourceErrInvalid,
		"dp-kind":     models.GatewayResourceErrUnsupportedKind,
		"dp-noname":   models.GatewayResourceErrInvalid,
		"dp-longname": models.GatewayResourceErrInvalid,
		"dp-pattern":  models.GatewayResourceErrInvalid,
		"dp-org":      models.GatewayResourceErrInvalid,
		"dp-dup":      models.GatewayResourceErrDuplicateName,
		"dp-taken":    models.GatewayResourceErrBudgetAlreadyExists,
	}, reasons)
	assert.Equal(t, models.GatewayResourceStatusSynced, resp.Resources["dp-ok"].Status)
	assert.NotContains(t, f.stored, "other-org", "an annotation for another organization stores nothing")
	assert.Equal(t, models.BudgetOriginControlPlane, f.stored["finance-monthly"].Origin, "a control-plane budget is untouched")
}

func TestGatewayResourceSync_OrganizationHandleIsLookedUpOnlyForAnAnnotation(t *testing.T) {
	f := newResourceSyncFixture(t)
	annotated := `, "annotations": {"gateway.api-platform.wso2.com/org-id": "wso2"}`

	f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", ""))}})
	assert.Zero(t, f.lookups, "no annotation, nothing to compare")

	resp := f.sync(t, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{
		item("dp-1", budgetDoc("shop-weekly", annotated)), item("dp-2", budgetDoc("support-weekly", annotated)),
	}})
	assert.Equal(t, 2, resp.Success)
	assert.Equal(t, 1, f.lookups, "once for the push")
}

func TestGatewayResourceSync_GatewayOfAnotherOrganizationIsNotFound(t *testing.T) {
	f := newResourceSyncFixture(t)

	_, err := f.svc.Sync(context.Background(), syncGateway.UUID.String(), "ou-acme", models.GatewayResourcesRequest{
		Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", ""))},
	})
	assert.ErrorIs(t, err, utils.ErrGatewayNotFound)

	_, err = f.svc.Sync(context.Background(), uuid.NewString(), "ou-wso2", models.GatewayResourcesRequest{})
	assert.ErrorIs(t, err, utils.ErrGatewayNotFound)
	assert.Empty(t, f.calls, "nothing was stored")
}

func TestGatewayResourceSync_StorageFailureStopsThePushAndIsNotNotFound(t *testing.T) {
	boom := errors.New("connection reset")
	svc := NewGatewayResourceSyncService(
		&repomocks.GatewayRepositoryMock{GetByUUIDFunc: func(string) (*models.Gateway, error) { return syncGateway, nil }},
		&repomocks.BudgetRepositoryMock{SaveForGatewayFunc: func(context.Context, *models.Budget) (bool, error) { return false, boom }},
		nil)

	resp, err := svc.Sync(context.Background(), syncGateway.UUID.String(), "ou-wso2", models.GatewayResourcesRequest{
		Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", ""))},
	})

	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, utils.ErrGatewayNotFound)
	assert.Nil(t, resp)
}
