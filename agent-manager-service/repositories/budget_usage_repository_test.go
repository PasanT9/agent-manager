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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/models"
)

func utcDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// usageFixture is a stored budget and a recorder of the changes the repository reports for it.
type usageFixture struct {
	repo    BudgetUsageRepository
	budget  *models.Budget
	usageID uuid.UUID
	changes []BudgetUsageChange
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	ouID := budgetTestOrg(t)
	budget := controlPlaneBudget(ouID, "llm-monthly")
	require.NoError(t, NewBudgetRepository(db.GetDB()).CreateForControlPlane(context.Background(), budget))
	return &usageFixture{repo: NewBudgetUsageRepository(db.GetDB()), budget: budget, usageID: uuid.New()}
}

func (f *usageFixture) report(t *testing.T, period time.Time, spent string, unpriced int64) {
	t.Helper()
	f.reportFor(t, f.usageID, period, spent, unpriced)
}

func (f *usageFixture) reportFor(t *testing.T, usageID uuid.UUID, period time.Time, spent string, unpriced int64) {
	t.Helper()
	require.NoError(t, f.repo.Record(context.Background(), []models.BudgetUsage{{
		BudgetID: f.budget.ID, BudgetUsageID: usageID, OUID: f.budget.OUID,
		Usage: map[string]string{"project": "support-bot"}, PeriodStart: period, Spent: spent, UnpricedRequests: unpriced,
	}}, func(_ context.Context, _ *gorm.DB, c BudgetUsageChange) error {
		f.changes = append(f.changes, c)
		return nil
	}))
}

// current returns the row of the limit as ForBudgets reads it.
func (f *usageFixture) current(t *testing.T) models.BudgetUsage {
	t.Helper()
	rows, err := f.repo.ForBudgets(context.Background(), f.budget.OUID, []uuid.UUID{f.budget.ID})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	return rows[0]
}

// Gateways report running totals, several of them for one shared limit, and one may lag: the
// stored total only ever rises within a period.
func TestBudgetUsageRepository_RecordKeepsTheHigherTotal(t *testing.T) {
	f := newUsageFixture(t)
	day := utcDay(2026, 11, 29)

	f.report(t, day, "12.50", 2)
	f.report(t, day, "9.00", 1) // a lagging gateway
	row := f.current(t)
	assert.Equal(t, "12.50", row.Spent)
	assert.EqualValues(t, 2, row.UnpricedRequests)

	f.report(t, day, "80.14", 1) // higher spent, lower unpriced: each field keeps its own maximum
	f.report(t, day, "9.99", 5)
	row = f.current(t)
	assert.Equal(t, "80.14", row.Spent, "decimal comparison, not text: 9.99 is not above 80.14")
	assert.EqualValues(t, 5, row.UnpricedRequests)
	assert.Equal(t, map[string]string{"project": "support-bot"}, row.Usage)

	// Only the writes that raised the total are reported, with the total each replaced.
	require.Len(t, f.changes, 3)
	assert.Equal(t, "0", f.changes[0].Before)
	assert.Equal(t, "12.50", f.changes[1].Before)
	assert.Equal(t, "80.14", f.changes[1].After.Spent)
	assert.Equal(t, "80.14", f.changes[2].Before, "an unpriced-only raise reports the spent it kept")
}

// Each period has its own row: a later period replaces the row, an earlier one is ignored.
func TestBudgetUsageRepository_RecordFollowsThePeriod(t *testing.T) {
	f := newUsageFixture(t)

	f.report(t, utcDay(2026, 11, 29), "40.00", 0)
	f.report(t, utcDay(2026, 11, 30), "1.00", 0)
	assert.Equal(t, "1.00", f.current(t).Spent, "a new period starts over, so the lower value is kept")
	assert.Equal(t, utcDay(2026, 11, 30), f.current(t).PeriodStart.UTC())

	changes := len(f.changes)
	f.report(t, utcDay(2026, 11, 29), "99.00", 0)
	assert.Equal(t, "1.00", f.current(t).Spent, "a late report of an earlier period is ignored")
	assert.Len(t, f.changes, changes, "an ignored report changes nothing")
}

// Every limit of a split budget has its own row, written in one batch.
func TestBudgetUsageRepository_RecordBatchOfSeveralLimits(t *testing.T) {
	f := newUsageFixture(t)
	day := utcDay(2026, 11, 29)
	a, b := uuid.New(), uuid.New()
	f.reportFor(t, a, day, "3.00", 0)

	require.NoError(t, f.repo.Record(context.Background(), []models.BudgetUsage{
		{BudgetID: f.budget.ID, BudgetUsageID: a, OUID: f.budget.OUID, Usage: map[string]string{}, PeriodStart: day, Spent: "2.00"},
		{BudgetID: f.budget.ID, BudgetUsageID: b, OUID: f.budget.OUID, Usage: map[string]string{}, PeriodStart: day, Spent: "7.00"},
	}, nil))

	rows, err := f.repo.ForBudgets(context.Background(), f.budget.OUID, []uuid.UUID{f.budget.ID})
	require.NoError(t, err)
	spent := map[uuid.UUID]string{}
	for _, r := range rows {
		spent[r.BudgetUsageID] = r.Spent
	}
	assert.Equal(t, map[uuid.UUID]string{a: "3.00", b: "7.00"}, spent)
}

// Gateways report the same limit at the same moment: no write may lower or lose another's total,
// and exactly one write reports raising it to the highest.
func TestBudgetUsageRepository_RecordConcurrentReports(t *testing.T) {
	f := newUsageFixture(t)
	day := utcDay(2026, 11, 29)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var reached []string
	for _, spent := range []string{"10.00", "42.00", "7.00", "99.50", "63.25", "99.49"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := f.repo.Record(context.Background(), []models.BudgetUsage{{
				BudgetID: f.budget.ID, BudgetUsageID: f.usageID, OUID: f.budget.OUID,
				Usage: map[string]string{}, PeriodStart: day, Spent: spent,
			}}, func(_ context.Context, _ *gorm.DB, c BudgetUsageChange) error {
				mu.Lock()
				defer mu.Unlock()
				reached = append(reached, c.After.Spent)
				return nil
			})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, "99.50", f.current(t).Spent)
	assert.Equal(t, 1, countOf(reached, "99.50"), "the highest total is reached by exactly one write")
}

func countOf(values []string, want string) int {
	n := 0
	for _, v := range values {
		if v == want {
			n++
		}
	}
	return n
}

// What a change hook writes commits with the spend, and a failing hook leaves the spend unwritten
// so the gateway's next report raises it again.
func TestBudgetUsageRepository_HookFailureRollsBackTheWrite(t *testing.T) {
	f := newUsageFixture(t)
	day := utcDay(2026, 11, 29)
	f.report(t, day, "5.00", 0)

	failure := errors.New("delivery queue unavailable")
	err := f.repo.Record(context.Background(), []models.BudgetUsage{{
		BudgetID: f.budget.ID, BudgetUsageID: f.usageID, OUID: f.budget.OUID,
		Usage: map[string]string{}, PeriodStart: day, Spent: "85.00",
	}}, func(context.Context, *gorm.DB, BudgetUsageChange) error { return failure })

	require.ErrorIs(t, err, failure)
	assert.Equal(t, "5.00", f.current(t).Spent)
}

// A new period deletes the older rows of the budget, and only those.
func TestBudgetUsageRepository_DeletePeriodsBefore(t *testing.T) {
	f := newUsageFixture(t)
	other := uuid.New()
	for _, day := range []int{27, 28, 29} {
		f.report(t, utcDay(2026, 11, day), "1.00", 0)
		f.reportFor(t, other, utcDay(2026, 11, day), "1.00", 0)
	}
	// Same-period replacement keeps one row per period; older periods were inserted before the
	// newer ones replaced nothing, so three rows per limit exist.
	var rows int64
	require.NoError(t, db.GetDB().Model(&models.BudgetUsage{}).Where("budget_id = ?", f.budget.ID).Count(&rows).Error)
	require.EqualValues(t, 6, rows)

	deleted, err := f.repo.DeletePeriodsBefore(context.Background(), f.budget.ID, utcDay(2026, 11, 29))
	require.NoError(t, err)
	assert.EqualValues(t, 4, deleted)
	require.NoError(t, db.GetDB().Model(&models.BudgetUsage{}).Where("budget_id = ?", f.budget.ID).Count(&rows).Error)
	assert.EqualValues(t, 2, rows)
}

// Usage is read per organization: another organization's id finds nothing.
func TestBudgetUsageRepository_ForBudgetsIsScopedToTheOrganization(t *testing.T) {
	f := newUsageFixture(t)
	f.report(t, utcDay(2026, 11, 29), "1.00", 0)

	rows, err := f.repo.ForBudgets(context.Background(), "ou-someone-else", []uuid.UUID{f.budget.ID})
	require.NoError(t, err)
	assert.Empty(t, rows)
}

// A usage row belongs to a budget of its own organization: the foreign key is (ou_id, budget_id),
// so a row naming another organization is refused, whatever the budget ID.
func TestBudgetUsageRepository_RecordRefusesAWrongOrganization(t *testing.T) {
	f := newUsageFixture(t)
	other := budgetTestOrg(t)
	err := f.repo.Record(context.Background(), []models.BudgetUsage{{
		BudgetID: f.budget.ID, BudgetUsageID: f.usageID, OUID: other,
		Usage: map[string]string{}, PeriodStart: utcDay(2026, 11, 29), Spent: "1.00",
	}}, nil)
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "a database error is expected: %v", err)
	assert.Equal(t, "23503", pgErr.Code, "foreign key violation")
	assert.Equal(t, "fk_budget_usages_ou_id_budget_id", pgErr.ConstraintName)

	var n int64
	require.NoError(t, db.GetDB().Model(&models.BudgetUsage{}).Where("budget_id = ?", f.budget.ID).Count(&n).Error)
	assert.Zero(t, n)
}

// Usage rows are removed with their budget.
func TestBudgetUsageRepository_RowsCascadeWithTheBudget(t *testing.T) {
	f := newUsageFixture(t)
	f.report(t, utcDay(2026, 11, 29), "1.00", 0)
	f.reportFor(t, uuid.New(), utcDay(2026, 11, 29), "2.00", 0)

	require.NoError(t, db.GetDB().Exec(`DELETE FROM budgets WHERE ou_id = ? AND id = ?`, f.budget.OUID, f.budget.ID).Error)
	var n int64
	require.NoError(t, db.GetDB().Model(&models.BudgetUsage{}).Where("budget_id = ?", f.budget.ID).Count(&n).Error)
	assert.Zero(t, n, "usage rows must follow their budget")
}
