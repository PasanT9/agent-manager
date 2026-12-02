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

// budgetTestOrg is a fresh organization whose budgets and usage are removed at cleanup.
func budgetTestOrg(t *testing.T) string {
	t.Helper()
	ouID := "ou-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		assert.NoError(t, db.GetDB().Exec(`DELETE FROM budgets WHERE ou_id = ?`, ouID).Error)
	})
	return ouID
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

// plainBudget has only what a budget must have: no description, warnings, split, filters or labels.
func plainBudget(ouID, name string) *models.Budget {
	return &models.Budget{
		OUID: ouID, Name: name, Origin: models.BudgetOriginControlPlane,
		Configuration: models.BudgetConfig{
			DisplayName: name, Status: models.BudgetStatusActive,
			Limit:   models.BudgetLimit{Amount: "10.00", Period: models.BudgetPeriodDay, Action: models.BudgetActionAllow},
			Filters: []models.BudgetFilter{}, Exemptions: []models.BudgetExemption{},
		},
	}
}

// budgetColumns is a budgets row as the database holds it, read with plain SQL.
type budgetColumns struct {
	DisplayName       string
	Description       *string
	Status            string
	LimitAmount       string
	LimitPeriod       string
	LimitAction       string
	LimitBlockAt      *int32
	SplitByType       *string
	SplitByExpression *string
	Filters           string
	Exemptions        string
	Thresholds        *string
	Channels          *string
	Labels            string
}

// Each field of the Budget kind is a column of its own, and reading the budget back returns the
// same configuration. Nothing of the budget is kept as one stored document.
func TestBudgetRepository_StoresEachFieldInItsColumn(t *testing.T) {
	ctx := context.Background()
	gdb := db.GetDB()
	repo := NewBudgetRepository(gdb)
	ouID := budgetTestOrg(t)
	b := controlPlaneBudget(ouID, "llm-monthly")
	desc := "Monthly cap per project"
	b.Configuration.Description = &desc
	b.Configuration.Limit.BlockAt = new(int32)
	*b.Configuration.Limit.BlockAt = 90
	b.Configuration.Limit.SplitBy = &models.BudgetSplit{Type: models.BudgetTypeAttribute, Expression: strPtr("claims.group")}
	b.Configuration.Exemptions = []models.BudgetExemption{{Type: models.BudgetTypeProject, ID: strPtr("sandbox")}}
	require.NoError(t, repo.CreateForControlPlane(ctx, b))

	var c budgetColumns
	require.NoError(t, gdb.Raw(`SELECT display_name, description, status, limit_amount, limit_period, limit_action,
		limit_block_at, split_by_type, split_by_expression, filters::text AS filters, exemptions::text AS exemptions,
		thresholds::text AS thresholds, channels::text AS channels, labels::text AS labels
		FROM budgets WHERE ou_id = ? AND name = ?`, ouID, "llm-monthly").Scan(&c).Error)
	assert.Equal(t, "Monthly llm-monthly", c.DisplayName)
	assert.Equal(t, &desc, c.Description)
	assert.Equal(t, "active", c.Status)
	assert.Equal(t, []string{"500.00", "month", "block"}, []string{c.LimitAmount, c.LimitPeriod, c.LimitAction})
	assert.Equal(t, int32(90), *c.LimitBlockAt)
	assert.Equal(t, "attribute", *c.SplitByType)
	assert.Equal(t, "claims.group", *c.SplitByExpression)
	assert.JSONEq(t, `[{"type": "llmProvider", "id": "openai-provider"}]`, c.Filters)
	assert.JSONEq(t, `[{"type": "project", "id": "sandbox"}]`, c.Exemptions)
	assert.JSONEq(t, `[80, 100]`, *c.Thresholds)
	assert.JSONEq(t, `["finops-mail"]`, *c.Channels)
	assert.JSONEq(t, `["finance"]`, c.Labels)
	assert.False(t, gdb.Migrator().HasColumn("budgets", "configuration"), "no stored document")
	assert.False(t, gdb.Migrator().HasColumn("budgets", "gateway_id"), "which gateway made a budget is not kept")

	got, err := repo.Get(ctx, ouID, "llm-monthly")
	require.NoError(t, err)
	assert.Equal(t, b.Configuration, got.Configuration)
	assert.Equal(t, models.BudgetOriginControlPlane, got.Origin)
	assert.Equal(t, "alice@example.com", got.CreatedBy)
	assert.NotEqual(t, uuid.Nil, got.ID)
}

// A budget with no warnings and no split has NULL in those columns and comes back without them; one
// whose warnings are empty lists comes back with them.
func TestBudgetRepository_OptionalFieldsRoundTrip(t *testing.T) {
	ctx := context.Background()
	gdb := db.GetDB()
	repo := NewBudgetRepository(gdb)
	ouID := budgetTestOrg(t)

	require.NoError(t, repo.CreateForControlPlane(ctx, plainBudget(ouID, "plain")))
	var nulls int64
	require.NoError(t, gdb.Raw(`SELECT COUNT(*) FROM budgets WHERE ou_id = ? AND name = 'plain' AND description IS NULL
		AND limit_block_at IS NULL AND split_by_type IS NULL AND thresholds IS NULL AND channels IS NULL`, ouID).Scan(&nulls).Error)
	assert.EqualValues(t, 1, nulls)
	got, err := repo.Get(ctx, ouID, "plain")
	require.NoError(t, err)
	assert.Nil(t, got.Configuration.Warnings)
	assert.Nil(t, got.Configuration.Limit.SplitBy)
	assert.Nil(t, got.Configuration.Description)
	assert.Empty(t, got.Configuration.Filters)
	assert.Empty(t, got.Configuration.Labels)

	empty := controlPlaneBudget(ouID, "empty-warnings")
	empty.Configuration.Warnings = &models.BudgetWarnings{}
	require.NoError(t, repo.CreateForControlPlane(ctx, empty))
	got, err = repo.Get(ctx, ouID, "empty-warnings")
	require.NoError(t, err)
	require.NotNil(t, got.Configuration.Warnings, "warnings with empty lists are not no warnings")
	assert.Empty(t, got.Configuration.Warnings.Thresholds)
	assert.Empty(t, got.Configuration.Warnings.Channels)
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

// Usage rows follow their budget when it is deleted.
func TestBudgetRepository_UsageFollowsItsBudget(t *testing.T) {
	ctx := context.Background()
	gdb := db.GetDB()
	repo := NewBudgetRepository(gdb)
	ouID := budgetTestOrg(t)

	b := plainBudget(ouID, "edge-daily")
	require.NoError(t, repo.CreateForControlPlane(ctx, b))
	require.NoError(t, gdb.Create(&models.BudgetUsage{
		BudgetID: b.ID, BudgetUsageID: uuid.New(), OUID: ouID, Usage: map[string]string{},
		PeriodStart: utcDay(2026, 11, 29), Spent: "1.25", UpdatedAt: b.UpdatedAt,
	}).Error)

	require.NoError(t, repo.Delete(ctx, ouID, "edge-daily"))
	var usages int64
	require.NoError(t, gdb.Model(&models.BudgetUsage{}).Where("budget_id = ?", b.ID).Count(&usages).Error)
	assert.Zero(t, usages, "usage rows must follow their budget")
}
