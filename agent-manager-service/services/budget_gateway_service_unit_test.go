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

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/eventhub"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/orgctx"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

var (
	budgetEgressGW  = &models.Gateway{UUID: uuid.MustParse("0192f4c1-0000-7000-8000-000000000001"), OUID: "ou-wso2", GatewayFunctionalityType: models.GatewayRoleEgress}
	budgetBothGW    = &models.Gateway{UUID: uuid.MustParse("0192f4c1-0000-7000-8000-000000000002"), OUID: "ou-wso2", GatewayFunctionalityType: models.GatewayRoleBoth}
	budgetIngressGW = &models.Gateway{UUID: uuid.MustParse("0192f4c1-0000-7000-8000-000000000003"), OUID: "ou-wso2", GatewayFunctionalityType: models.GatewayRoleIngress}
)

func monthlyBudget(origin models.BudgetOrigin) *models.Budget {
	desc := "Caps what support agents spend on LLMs"
	blockAt := int32(90)
	b := &models.Budget{
		ID: uuid.MustParse("0192f4c1-1111-7000-8000-00000000000b"), OUID: "ou-wso2", Name: "support-llm-monthly",
		Origin: origin, CreatedBy: "alice@wso2.com", UpdatedAt: time.Date(2026, 6, 3, 10, 30, 0, 123000, time.FixedZone("IST", 19800)),
		Configuration: models.BudgetConfig{
			DisplayName: "Support LLM spend", Description: &desc, Status: models.BudgetStatusActive,
			Limit:    models.BudgetLimit{Amount: "500", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock, BlockAt: &blockAt},
			Filters:  []models.BudgetFilter{{Type: models.BudgetTypeProject, ID: strPtr("online-shop")}},
			Warnings: &models.BudgetWarnings{Thresholds: []int32{80}, Channels: []string{"platform-slack"}},
			Labels:   []string{"finops"},
		},
	}
	if origin == models.BudgetOriginGateway {
		gw := budgetBothGW.UUID
		b.GatewayID = &gw
	}
	return b
}

type budgetGatewayFixture struct {
	svc     *budgetGatewayService
	hub     *recordingEventHub
	budgets []models.Budget
}

func newBudgetGatewayFixture(t *testing.T, gateways ...*models.Gateway) *budgetGatewayFixture {
	t.Helper()
	f := &budgetGatewayFixture{hub: &recordingEventHub{}}
	gatewayRepo := &repomocks.GatewayRepositoryMock{
		GetByOrganizationIDFunc: func(_ context.Context, ouID string) ([]*models.Gateway, error) {
			var out []*models.Gateway
			for _, g := range gateways {
				if g.OUID == ouID {
					out = append(out, g)
				}
			}
			return out, nil
		},
		GetByUUIDFunc: func(id string) (*models.Gateway, error) {
			for _, g := range gateways {
				if g.UUID.String() == id {
					return g, nil
				}
			}
			return nil, gorm.ErrRecordNotFound
		},
	}
	budgetRepo := &repomocks.BudgetRepositoryMock{
		ListForGatewayFunc: func(_ context.Context, ouID string) ([]models.Budget, error) { return f.budgets, nil },
	}
	handle := func(_ context.Context, ouID string) (string, error) { return "wso2-" + ouID, nil }
	f.svc = newBudgetGatewayService(budgetRepo, gatewayRepo, NewGatewayEventsService(f.hub), handle)
	return f
}

// published returns the gateway ids that got an event of the type, in order.
func (f *budgetGatewayFixture) published(eventType string) []string {
	var ids []string
	for _, evt := range f.hub.published {
		if string(evt.EventType) == eventType {
			ids = append(ids, evt.GatewayID)
		}
	}
	return ids
}

func TestBudgetGatewayService_CreatedGoesToEveryEgressGatewayOfTheOrganization(t *testing.T) {
	otherOrg := &models.Gateway{UUID: uuid.New(), OUID: "ou-other", GatewayFunctionalityType: models.GatewayRoleEgress}
	f := newBudgetGatewayFixture(t, budgetEgressGW, budgetBothGW, budgetIngressGW, otherOrg)
	ctx := orgctx.WithResolvedOrg(context.Background(), orgctx.ResolvedOrg{OUID: "ou-wso2", OuHandle: "wso2"})

	f.svc.BudgetSaved(ctx, monthlyBudget(models.BudgetOriginControlPlane), true)

	assert.Equal(t, []string{budgetEgressGW.UUID.String(), budgetBothGW.UUID.String()}, f.published(BudgetEventCreated),
		"egress and both gateways of this organization; not the ingress one, not another organization's")
	require.Len(t, f.hub.published, 2)
	evt := f.hub.published[0]
	assert.Equal(t, "CREATE", evt.Action)
	assert.Equal(t, "0192f4c1-1111-7000-8000-00000000000b", evt.EntityID, "the budget id, so a reconnect replays only the latest event")

	var envelope struct {
		Type    string                     `json:"type"`
		Payload map[string]json.RawMessage `json:"payload"`
	}
	require.NoError(t, json.Unmarshal([]byte(evt.EventData), &envelope))
	assert.Equal(t, "budget.created", envelope.Type)
	assert.JSONEq(t, `"0192f4c1-1111-7000-8000-00000000000b"`, string(envelope.Payload["budgetId"]))
	assert.JSONEq(t, `"2026-06-03T05:00:00.000123Z"`, string(envelope.Payload["updatedAt"]), "UTC")
	assert.JSONEq(t, `{
		"apiVersion": "gateway.api-platform.choreolabs.com/v1",
		"kind": "Budget",
		"metadata": {"name": "support-llm-monthly", "annotations": {"gateway.api-platform.wso2.com/org-id": "wso2"}},
		"spec": {
			"status": "active",
			"limit": {"amount": "500", "period": "month", "action": "block", "blockAt": 90},
			"filters": [{"type": "project", "id": "online-shop"}],
			"exemptions": []
		}
	}`, string(envelope.Payload["budget"]), "without display name, description, warnings and labels")
}

func TestBudgetGatewayService_UpdatedAndDeleted(t *testing.T) {
	f := newBudgetGatewayFixture(t, budgetEgressGW)
	ctx := context.Background()
	b := monthlyBudget(models.BudgetOriginControlPlane)

	f.svc.BudgetSaved(ctx, b, false)
	f.svc.BudgetDeleted(ctx, b)

	require.Len(t, f.hub.published, 2)
	updated, deleted := f.hub.published[0], f.hub.published[1]
	assert.Equal(t, eventhub.EventType("budget.updated"), updated.EventType)
	assert.Equal(t, "UPDATE", updated.Action)
	assert.Equal(t, eventhub.EventType("budget.deleted"), deleted.EventType)
	assert.Equal(t, "DELETE", deleted.Action)
	assert.Equal(t, b.ID.String(), deleted.EntityID)
	var envelope struct {
		Payload models.BudgetDeletedPayload `json:"payload"`
	}
	require.NoError(t, json.Unmarshal([]byte(deleted.EventData), &envelope))
	assert.Equal(t, models.BudgetDeletedPayload{BudgetID: b.ID.String()}, envelope.Payload)
}

func TestBudgetGatewayService_GatewayBudgetsAreNeverSentBack(t *testing.T) {
	f := newBudgetGatewayFixture(t, budgetEgressGW, budgetBothGW)
	b := monthlyBudget(models.BudgetOriginGateway)

	f.svc.BudgetSaved(context.Background(), b, true)
	f.svc.BudgetSaved(context.Background(), b, false)
	f.svc.BudgetDeleted(context.Background(), b)

	assert.Empty(t, f.hub.published)
}

func TestBudgetGatewayService_AFailureIsNotRetriedAndDoesNotStopTheOthers(t *testing.T) {
	f := newBudgetGatewayFixture(t, budgetEgressGW, budgetBothGW)
	attempts := 0
	f.hub.fail = func(evt eventhub.Event) error {
		attempts++
		if attempts == 1 {
			return errors.New("hub unavailable")
		}
		return nil
	}

	f.svc.BudgetSaved(context.Background(), monthlyBudget(models.BudgetOriginControlPlane), true)

	assert.Equal(t, 2, attempts, "one attempt per gateway, none repeated")
	assert.Equal(t, []string{budgetBothGW.UUID.String()}, f.published(BudgetEventCreated), "the second gateway still got it")
}

func TestBudgetGatewayService_NoEventWhenTheOrganizationHandleIsUnknown(t *testing.T) {
	f := newBudgetGatewayFixture(t, budgetEgressGW)
	f.svc.orgHandle = func(context.Context, string) (string, error) { return "", errors.New("identity provider down") }

	f.svc.BudgetSaved(context.Background(), monthlyBudget(models.BudgetOriginControlPlane), true)

	assert.Empty(t, f.hub.published, "the gateway reads the budget when it next connects")
}

func TestBudgetGatewayService_ForGateway(t *testing.T) {
	f := newBudgetGatewayFixture(t, budgetEgressGW, budgetIngressGW, &models.Gateway{
		UUID: uuid.MustParse("0192f4c1-0000-7000-8000-000000000009"), OUID: "ou-other", GatewayFunctionalityType: models.GatewayRoleEgress,
	})
	f.budgets = []models.Budget{*monthlyBudget(models.BudgetOriginControlPlane)}
	ctx := context.Background()

	t.Run("an egress gateway gets the control-plane budgets", func(t *testing.T) {
		got, err := f.svc.ForGateway(ctx, "ou-wso2", budgetEgressGW.UUID.String())
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "support-llm-monthly", got[0].Budget.Metadata.Name)
		assert.Equal(t, "wso2-ou-wso2", got[0].Budget.Metadata.Annotations[models.BudgetOrgAnnotation])
		assert.Empty(t, got[0].Budget.Spec.DisplayName)
		assert.Nil(t, got[0].Budget.Spec.Warnings)
	})
	t.Run("an ingress gateway gets an empty list, not null", func(t *testing.T) {
		got, err := f.svc.ForGateway(ctx, "ou-wso2", budgetIngressGW.UUID.String())
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, "[]", string(body))
	})
	t.Run("an unknown gateway is not found", func(t *testing.T) {
		_, err := f.svc.ForGateway(ctx, "ou-wso2", uuid.NewString())
		assert.ErrorIs(t, err, utils.ErrGatewayNotFound)
	})
	t.Run("a gateway of another organization is not found", func(t *testing.T) {
		_, err := f.svc.ForGateway(ctx, "ou-wso2", "0192f4c1-0000-7000-8000-000000000009")
		assert.ErrorIs(t, err, utils.ErrGatewayNotFound)
	})
	t.Run("a storage failure is not reported as not found", func(t *testing.T) {
		boom := errors.New("connection reset")
		svc := newBudgetGatewayService(&repomocks.BudgetRepositoryMock{
			ListForGatewayFunc: func(context.Context, string) ([]models.Budget, error) { return nil, boom },
		}, &repomocks.GatewayRepositoryMock{
			GetByUUIDFunc: func(string) (*models.Gateway, error) { return budgetEgressGW, nil },
		}, nil, f.svc.orgHandle)
		_, err := svc.ForGateway(ctx, "ou-wso2", budgetEgressGW.UUID.String())
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, utils.ErrGatewayNotFound)
	})
}
