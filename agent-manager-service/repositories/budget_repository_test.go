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
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// budgetTestOrg is a fresh organization whose budgets, gateways and usage are removed at cleanup.
func budgetTestOrg(t *testing.T) string {
	t.Helper()
	ouID := "ou-" + uuid.NewString()[:8]
	gdb := db.GetDB()
	t.Cleanup(func() {
		assert.NoError(t, gdb.Where("ou_id = ?", ouID).Delete(&models.Budget{}).Error)
		assert.NoError(t, gdb.Exec(`DELETE FROM gateways WHERE ou_id = ?`, ouID).Error)
	})
	return ouID
}

// budgetTestGateway inserts a gateway of the organization and returns its id.
func budgetTestGateway(t *testing.T, ouID string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	name := "gw-" + id.String()[:8]
	require.NoError(t, db.GetDB().Exec(
		`INSERT INTO gateways (uuid, name, display_name, vhost, gateway_functionality_type, ou_id, is_active)
		 VALUES (?, ?, ?, ?, ?, ?, TRUE)`,
		id, name, name, "gw.example", models.GatewayRoleEgress, ouID,
	).Error)
	return id
}

func controlPlaneBudget(ouID, name string) *models.Budget {
	displayName := "Monthly " + name
	return &models.Budget{
		OUID: ouID, Name: name, Origin: models.BudgetOriginControlPlane, CreatedBy: "alice@example.com",
		Configuration: models.BudgetConfig{
			DisplayName: displayName, Status: models.BudgetStatusActive,
			Limit: models.BudgetLimit{
				Amount: "500.00", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock,
				SplitBy: &models.BudgetSplit{Type: models.BudgetTypeProject},
			},
			Filters:    []models.BudgetFilter{{Type: models.BudgetTypeLLMProvider, ID: strPtr("openai-provider")}},
			Exemptions: []models.BudgetExemption{},
			Warnings:   &models.BudgetWarnings{Thresholds: []int32{80, 100}, Channels: []string{"finops-mail"}},
			Labels:     []string{"finance"},
		},
	}
}

func gatewayBudget(ouID string, gatewayID uuid.UUID, name string) *models.Budget {
	return &models.Budget{
		OUID: ouID, Name: name, Origin: models.BudgetOriginGateway, GatewayID: &gatewayID,
		Configuration: models.BudgetConfig{
			DisplayName: name, Status: models.BudgetStatusActive,
			Limit:   models.BudgetLimit{Amount: "10.00", Period: models.BudgetPeriodDay, Action: models.BudgetActionAllow},
			Filters: []models.BudgetFilter{}, Exemptions: []models.BudgetExemption{},
		},
	}
}

// The whole Budget kind is stored, named after the budget; reading it back returns the spec and
// the labels that live under metadata.
func TestBudgetRepository_StoresTheWholeKind(t *testing.T) {
	ctx := context.Background()
	repo := NewBudgetRepository(db.GetDB())
	ouID := budgetTestOrg(t)
	require.NoError(t, repo.CreateForControlPlane(ctx, controlPlaneBudget(ouID, "llm-monthly")))

	var stored string
	require.NoError(t, db.GetDB().Raw(`SELECT configuration::text FROM budgets WHERE ou_id = ? AND name = ?`, ouID, "llm-monthly").
		Scan(&stored).Error)
	assert.JSONEq(t, `{
		"apiVersion": "gateway.api-platform.choreolabs.com/v1", "kind": "Budget",
		"metadata": {"name": "llm-monthly", "labels": ["finance"]},
		"spec": {
			"displayName": "Monthly llm-monthly", "status": "active",
			"limit": {"amount": "500.00", "period": "month", "action": "block", "splitBy": {"type": "project"}},
			"filters": [{"type": "llmProvider", "id": "openai-provider"}], "exemptions": [],
			"warnings": {"thresholds": [80, 100], "channels": ["finops-mail"]}
		}}`, stored)

	got, err := repo.Get(ctx, ouID, "llm-monthly")
	require.NoError(t, err)
	assert.Equal(t, controlPlaneBudget(ouID, "llm-monthly").Configuration, got.Configuration)
	assert.Equal(t, models.BudgetOriginControlPlane, got.Origin)
	assert.Nil(t, got.GatewayID)
	assert.NotEqual(t, uuid.Nil, got.ID)
}

// A budget name is unique in an organization, and only there.
func TestBudgetRepository_NameIsUniquePerOrganization(t *testing.T) {
	ctx := context.Background()
	repo := NewBudgetRepository(db.GetDB())
	acme, globex := budgetTestOrg(t), budgetTestOrg(t)

	require.NoError(t, repo.CreateForControlPlane(ctx, controlPlaneBudget(acme, "llm-monthly")))
	err := repo.CreateForControlPlane(ctx, controlPlaneBudget(acme, "llm-monthly"))
	assert.ErrorIs(t, err, utils.ErrBudgetAlreadyExists)

	require.NoError(t, repo.CreateForControlPlane(ctx, controlPlaneBudget(globex, "llm-monthly")),
		"another organization may use the same name")
	_, err = repo.Get(ctx, globex, "llm-monthly")
	require.NoError(t, err)

	_, err = repo.Get(ctx, globex, "missing")
	assert.ErrorIs(t, err, utils.ErrBudgetNotFound)
	assert.ErrorIs(t, repo.Delete(ctx, globex, "missing"), utils.ErrBudgetNotFound)

	taken, err := repo.TakenNames(ctx, acme, []string{"llm-monthly", "other"})
	require.NoError(t, err)
	assert.Equal(t, []string{"llm-monthly"}, taken)
}

// An import saves all of its budgets or none: one taken name leaves the earlier creates and the
// updates unsaved, and names the budget.
func TestBudgetRepository_CreateManyIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	repo := NewBudgetRepository(db.GetDB())
	ouID := budgetTestOrg(t)
	existing := controlPlaneBudget(ouID, "existing")
	require.NoError(t, repo.CreateForControlPlane(ctx, existing))

	changed := *existing
	changed.Configuration.Limit.Amount = "900.00"
	err := repo.CreateManyForControlPlane(ctx,
		[]*models.Budget{controlPlaneBudget(ouID, "first"), controlPlaneBudget(ouID, "existing")},
		[]*models.Budget{&changed})

	var taken *BudgetNameTakenError
	require.ErrorAs(t, err, &taken)
	assert.Equal(t, "existing", taken.Name)
	assert.ErrorIs(t, err, utils.ErrBudgetAlreadyExists)
	_, err = repo.Get(ctx, ouID, "first")
	assert.ErrorIs(t, err, utils.ErrBudgetNotFound, "the create before the failure must roll back")

	err = repo.CreateManyForControlPlane(ctx, []*models.Budget{controlPlaneBudget(ouID, "first")}, []*models.Budget{&changed})
	require.NoError(t, err)
	got, err := repo.Get(ctx, ouID, "existing")
	require.NoError(t, err)
	assert.Equal(t, "900.00", got.Configuration.Limit.Amount)
	assert.True(t, got.UpdatedAt.After(got.CreatedAt) || got.UpdatedAt.Equal(got.CreatedAt))
}

// A gateway's budgets go with the gateway: through the foreign key when its row is removed, and
// by the repository when the gateway is deleted softly. Usage rows follow their budget. Budgets
// of the control plane and of other gateways stay.
func TestBudgetRepository_GatewayCascade(t *testing.T) {
	ctx := context.Background()
	gdb := db.GetDB()
	repo := NewBudgetRepository(gdb)
	ouID := budgetTestOrg(t)
	hardGateway, softGateway := budgetTestGateway(t, ouID), budgetTestGateway(t, ouID)

	require.NoError(t, repo.CreateForControlPlane(ctx, controlPlaneBudget(ouID, "central")))
	for _, b := range []*models.Budget{
		gatewayBudget(ouID, hardGateway, "hard-gw-budget"), gatewayBudget(ouID, softGateway, "soft-gw-budget"),
	} {
		stored, err := repo.SaveForGateway(ctx, b)
		require.NoError(t, err)
		require.True(t, stored)
	}
	hard, err := repo.Get(ctx, ouID, "hard-gw-budget")
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&models.BudgetUsage{
		BudgetID: hard.ID, BudgetUsageID: uuid.New(), OUID: ouID, Usage: map[string]string{},
		PeriodStart: utcDay(2026, 11, 29), Spent: "1.25", UpdatedAt: hard.UpdatedAt,
	}).Error)

	require.NoError(t, gdb.Exec(`DELETE FROM gateways WHERE uuid = ?`, hardGateway).Error)
	_, err = repo.Get(ctx, ouID, "hard-gw-budget")
	assert.ErrorIs(t, err, utils.ErrBudgetNotFound, "the foreign key must remove the gateway's budget")
	var usages int64
	require.NoError(t, gdb.Model(&models.BudgetUsage{}).Where("budget_id = ?", hard.ID).Count(&usages).Error)
	assert.Zero(t, usages, "usage rows must follow their budget")

	require.NoError(t, NewGatewayRepo(gdb).Delete(softGateway.String(), ouID))
	_, err = repo.Get(ctx, ouID, "soft-gw-budget")
	assert.ErrorIs(t, err, utils.ErrBudgetNotFound, "a soft delete must remove the gateway's budgets too")
	_, err = repo.Get(ctx, ouID, "central")
	assert.NoError(t, err, "a control-plane budget is not the gateway's")
}

// Only the gateway that pushed a budget may replace it, and the replacement keeps what the
// control plane owns; a name held by a control-plane budget or another gateway's refuses the push.
func TestBudgetRepository_SaveForGateway(t *testing.T) {
	ctx := context.Background()
	repo := NewBudgetRepository(db.GetDB())
	ouID := budgetTestOrg(t)
	gw1, gw2 := budgetTestGateway(t, ouID), budgetTestGateway(t, ouID)

	pushed := gatewayBudget(ouID, gw1, "edge-daily")
	stored, err := repo.SaveForGateway(ctx, pushed)
	require.NoError(t, err)
	require.True(t, stored)
	first, err := repo.Get(ctx, ouID, "edge-daily")
	require.NoError(t, err)
	assert.Equal(t, pushed.ID, first.ID)

	// The control plane adds what gateways never get.
	desc := "Daily cap for the edge gateway"
	first.Configuration.DisplayName, first.Configuration.Description = "Edge daily", &desc
	first.Configuration.Warnings = &models.BudgetWarnings{Thresholds: []int32{90}, Channels: []string{"finops-mail"}}
	require.NoError(t, repo.Update(ctx, first))

	// The gateway pushes a new limit.
	repush := gatewayBudget(ouID, gw1, "edge-daily")
	repush.Configuration.Limit.Amount = "25.00"
	stored, err = repo.SaveForGateway(ctx, repush)
	require.NoError(t, err)
	assert.True(t, stored)
	got, err := repo.Get(ctx, ouID, "edge-daily")
	require.NoError(t, err)
	assert.Equal(t, first.ID, got.ID, "a re-push keeps the budget's id")
	assert.Equal(t, "25.00", got.Configuration.Limit.Amount)
	assert.Equal(t, "Edge daily", got.Configuration.DisplayName)
	assert.Equal(t, &desc, got.Configuration.Description)
	assert.Equal(t, []int32{90}, got.Configuration.Warnings.Thresholds)

	stored, err = repo.SaveForGateway(ctx, gatewayBudget(ouID, gw2, "edge-daily"))
	require.NoError(t, err)
	assert.False(t, stored, "another gateway's budget holds the name")
	require.NoError(t, repo.CreateForControlPlane(ctx, controlPlaneBudget(ouID, "central")))
	stored, err = repo.SaveForGateway(ctx, gatewayBudget(ouID, gw1, "central"))
	require.NoError(t, err)
	assert.False(t, stored, "a control-plane budget holds the name")

	cp, err := repo.ListForGateway(ctx, ouID)
	require.NoError(t, err)
	require.Len(t, cp, 1)
	assert.Equal(t, "central", cp[0].Name)
}

func TestBudgetRepository_DeleteForGateway(t *testing.T) {
	ctx := context.Background()
	repo := NewBudgetRepository(db.GetDB())
	ouID := budgetTestOrg(t)
	gw1, gw2 := budgetTestGateway(t, ouID), budgetTestGateway(t, ouID)
	for _, b := range []*models.Budget{
		gatewayBudget(ouID, gw1, "a"), gatewayBudget(ouID, gw1, "b"), gatewayBudget(ouID, gw1, "c"), gatewayBudget(ouID, gw2, "d"),
	} {
		_, err := repo.SaveForGateway(ctx, b)
		require.NoError(t, err)
	}
	names := func() []string {
		all, err := repo.List(ctx, ouID)
		require.NoError(t, err)
		out := []string{}
		for _, b := range all {
			out = append(out, b.Name)
		}
		return out
	}

	require.NoError(t, repo.DeleteForGateway(ctx, ouID, gw1, []string{"a", "d"}))
	assert.Equal(t, []string{"b", "c", "d"}, names(), "only the gateway's own budgets named go")

	require.NoError(t, repo.DeleteForGatewayExcept(ctx, ouID, gw1, []string{"c"}))
	assert.Equal(t, []string{"c", "d"}, names(), "everything of the gateway not kept goes")
}
