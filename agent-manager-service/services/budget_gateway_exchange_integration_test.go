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

package services

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// exchangeOrg is an organization with an egress gateway and a control-plane budget named
// support-llm-monthly, over the real repositories.
type exchangeOrg struct {
	ouID      string
	gatewayID uuid.UUID
	budget    *models.Budget
}

func newExchangeOrg(t *testing.T) exchangeOrg {
	t.Helper()
	gdb := db.GetDB()
	org := exchangeOrg{ouID: "ou-" + uuid.NewString()[:8], gatewayID: uuid.New()}
	require.NoError(t, gdb.Exec(
		`INSERT INTO gateways (uuid, name, display_name, vhost, gateway_functionality_type, ou_id, is_active)
		 VALUES (?, ?, ?, 'gw.example', ?, ?, TRUE)`,
		org.gatewayID, "gw-"+org.gatewayID.String()[:8], "gateway", models.GatewayRoleEgress, org.ouID).Error)
	org.budget = &models.Budget{
		OUID: org.ouID, Name: "support-llm-monthly", Origin: models.BudgetOriginControlPlane, CreatedBy: "alice@wso2.com",
		Configuration: models.BudgetConfig{
			DisplayName: "Support LLM spend", Status: models.BudgetStatusActive,
			Limit:      models.BudgetLimit{Amount: "500", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock},
			Filters:    []models.BudgetFilter{},
			Exemptions: []models.BudgetExemption{},
		},
	}
	require.NoError(t, repositories.NewBudgetRepository(gdb).CreateForControlPlane(context.Background(), org.budget))
	t.Cleanup(func() {
		gdb.Exec(`DELETE FROM budgets WHERE ou_id = ?`, org.ouID)
		gdb.Exec(`DELETE FROM cost_usages WHERE ou_id = ?`, org.ouID)
		gdb.Exec(`DELETE FROM cost_report_cursors WHERE ou_id = ?`, org.ouID)
		gdb.Exec(`DELETE FROM model_prices WHERE ou_id = ?`, org.ouID)
		gdb.Exec(`DELETE FROM gateways WHERE ou_id = ?`, org.ouID)
	})
	return org
}

func newExchangeUsageService(now time.Time) *budgetUsageService {
	gdb := db.GetDB()
	svc := NewBudgetUsageService(
		repositories.NewBudgetRepository(gdb), repositories.NewBudgetUsageRepository(gdb),
		repositories.NewGatewayRepo(gdb), nil, time.Hour,
	).(*budgetUsageService)
	svc.now = func() time.Time { return now }
	return svc
}

func newExchangeCostService(now time.Time) *costReportService {
	gdb := db.GetDB()
	svc := NewCostReportService(repositories.NewCostUsageRepository(gdb), repositories.NewGatewayRepo(gdb)).(*costReportService)
	svc.now = func() time.Time { return now }
	return svc
}

// reportCost sends a cost.report from the organization's gateway and returns the acknowledgement it
// was answered with (nil when none was sent).
func (o exchangeOrg) reportCost(t *testing.T, svc *costReportService, source string, seq uint64, rows ...models.ReportedCostUsage) *models.CostAck {
	t.Helper()
	raw := make([]json.RawMessage, len(rows))
	for i, row := range rows {
		b, err := json.Marshal(row)
		require.NoError(t, err)
		raw[i] = b
	}
	payload, err := json.Marshal(models.CostReportMessage{Source: source, Seq: seq, Rows: raw})
	require.NoError(t, err)
	var ack *models.CostAck
	svc.HandleGatewayMessage(context.Background(), o.gatewayID.String(), payload, func(msg any) error {
		out := msg.(models.GatewayOutboundMessage)
		require.Equal(t, models.GatewayMessageCostAck, out.Type)
		a := out.Payload.(models.CostAck)
		ack = &a
		return nil
	})
	return ack
}

func (o exchangeOrg) report(t *testing.T, svc *budgetUsageService, msg models.BudgetUsageMessage) {
	t.Helper()
	payload, err := json.Marshal(msg)
	require.NoError(t, err)
	svc.HandleGatewayMessage(context.Background(), o.gatewayID.String(), payload, nil)
}

// stored returns the budget's usage rows as the console reads them.
func storedUsage(t *testing.T, ouID string, budgetID uuid.UUID) []models.BudgetUsage {
	t.Helper()
	rows, err := repositories.NewBudgetUsageRepository(db.GetDB()).ForBudgets(context.Background(), ouID, []uuid.UUID{budgetID})
	require.NoError(t, err)
	return rows
}

func TestGatewayExchange_RepeatedLateAndLowerTotalsNeverLowerAStoredTotal(t *testing.T) {
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	org := newExchangeOrg(t)
	svc := newExchangeUsageService(now)
	report := func(spent string, unpriced int64) {
		org.report(t, svc, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage(spent, unpriced)}})
	}
	only := func() models.BudgetUsage {
		rows := storedUsage(t, org.ouID, org.budget.ID)
		require.Len(t, rows, 1)
		return rows[0]
	}

	report("10.00", 2) // written inline: the service is not started
	assert.Equal(t, "10.00", only().Spent)

	report("10.00", 2) // repeated
	report("4.25", 0)  // late, from a gateway that lags
	got := only()
	assert.Equal(t, "10.00", got.Spent)
	assert.EqualValues(t, 2, got.UnpricedRequests)

	report("12.50", 1) // a real increase
	got = only()
	assert.Equal(t, "12.50", got.Spent)
	assert.EqualValues(t, 2, got.UnpricedRequests, "the counter is a total too: it never drops")

	report("11.00", 5) // lower spend, higher counter: each total keeps its own maximum
	got = only()
	assert.Equal(t, "12.50", got.Spent)
	assert.EqualValues(t, 5, got.UnpricedRequests)

	// Held reports reach the same result: lower, higher and repeated ones coalesce to the maximum.
	require.NoError(t, svc.Start(context.Background()))
	report("9.00", 0)
	report("13.75", 5)
	report("13.00", 5)
	require.NoError(t, svc.Stop())
	assert.Equal(t, "13.75", only().Spent)

	// A report of an earlier period is ignored; the next period starts its own row.
	lastMonth := monthlyUsage("999.00", 0)
	lastMonth.PeriodStart = "2026-05-01"
	org.report(t, svc, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{lastMonth}})
	assert.Equal(t, "13.75", only().Spent)
	assert.True(t, only().PeriodStart.Equal(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)), "still the June row")
}

func TestGatewayExchange_TwoOrganizationsStayIsolated(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	wso2, acme := newExchangeOrg(t), newExchangeOrg(t)
	gdb := db.GetDB()

	t.Run("budgets sent to a gateway are its organization's, though both are named alike", func(t *testing.T) {
		svc := NewBudgetGatewayService(repositories.NewBudgetRepository(gdb), repositories.NewGatewayRepo(gdb), NewGatewayEventsService(&recordingEventHub{}),
			func(_ context.Context, ouID string) (string, error) { return "handle-of-" + ouID, nil })

		for _, org := range []exchangeOrg{wso2, acme} {
			got, err := svc.ForGateway(ctx, org.ouID, org.gatewayID.String())
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, org.budget.ID.String(), got[0].BudgetID)
			assert.Equal(t, "handle-of-"+org.ouID, got[0].Budget.Metadata.Annotations[models.BudgetOrgAnnotation])
		}
		_, err := svc.ForGateway(ctx, wso2.ouID, acme.gatewayID.String())
		assert.ErrorIs(t, err, utils.ErrGatewayNotFound, "another organization's gateway is not found")
	})

	t.Run("usage and cost totals land in the reporting gateway's organization", func(t *testing.T) {
		usage, costSvc := newExchangeUsageService(now), newExchangeCostService(now)
		// The same usage uuid, cost key, budget name, month and source in both organizations.
		wso2.report(t, usage, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("100.00", 4)}})
		acme.report(t, usage, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("5.00", 0)}})
		require.Equal(t, "applied", wso2.reportCost(t, costSvc, "src", 1, juneCost(costKey1, "42.10", 1, 0)).Status)
		require.Equal(t, "applied", acme.reportCost(t, costSvc, "src", 1, juneCost(costKey1, "7.00", 0, 0)).Status)

		for org, want := range map[string]string{wso2.ouID: "100.00", acme.ouID: "5.00"} {
			budgetID := wso2.budget.ID
			if org == acme.ouID {
				budgetID = acme.budget.ID
			}
			rows := storedUsage(t, org, budgetID)
			require.Len(t, rows, 1)
			assert.Equal(t, want, rows[0].Spent)
			assert.Equal(t, org, rows[0].OUID)
		}
		assert.Empty(t, storedUsage(t, acme.ouID, wso2.budget.ID), "another organization's budget id reads nothing")
		assert.Empty(t, storedUsage(t, wso2.ouID, acme.budget.ID))

		costs := repositories.NewCostUsageRepository(gdb)
		from := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		for org, want := range map[string]string{wso2.ouID: "42.1", acme.ouID: "7"} {
			rows, err := costs.Since(ctx, org, from)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, want, rows[0].Cost)
		}

		// Retention in one organization does not touch the other's months.
		deleted, err := costs.DeleteBefore(ctx, wso2.ouID, time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		assert.EqualValues(t, 1, deleted)
		rows, err := costs.Since(ctx, acme.ouID, from)
		require.NoError(t, err)
		assert.Len(t, rows, 1)
	})

	t.Run("a gateway's pushed budgets are kept apart too", func(t *testing.T) {
		budgetRepo := repositories.NewBudgetRepository(gdb)
		sync := NewGatewayResourceSyncService(repositories.NewGatewayRepo(gdb), budgetRepo,
			func(_ context.Context, ouID string) (string, error) { return "handle-of-" + ouID, nil })
		push := func(org exchangeOrg, req models.GatewayResourcesRequest) *models.GatewayResourcesResponse {
			resp, err := sync.Sync(ctx, org.gatewayID.String(), org.ouID, req)
			require.NoError(t, err)
			return resp
		}
		weekly := models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{item("dp-1", budgetDoc("shop-weekly", ""))}}

		// The name is free in each organization, and taken only by the control-plane budget of the same one.
		assert.Equal(t, 1, push(wso2, weekly).Success)
		assert.Equal(t, 1, push(acme, weekly).Success)
		clash := push(wso2, models.GatewayResourcesRequest{Resources: []models.GatewayResourceItem{item("dp-2", budgetDoc("support-llm-monthly", ""))}})
		assert.Equal(t, models.GatewayResourceErrBudgetAlreadyExists, clash.Resources["dp-2"].Error)

		// A complete push removes nothing: which gateway made a budget is not kept.
		push(wso2, models.GatewayResourcesRequest{Complete: true})
		names := func(org exchangeOrg) []string {
			all, err := budgetRepo.List(ctx, org.ouID)
			require.NoError(t, err)
			out := make([]string, 0, len(all))
			for _, b := range all {
				out = append(out, b.Name)
			}
			return out
		}
		assert.Equal(t, []string{"shop-weekly", "support-llm-monthly"}, names(wso2))
		assert.Equal(t, []string{"shop-weekly", "support-llm-monthly"}, names(acme))

		// A deletion the gateway reports removes only its own organization's budget of that name.
		push(wso2, models.GatewayResourcesRequest{Deleted: []models.GatewayResourceItem{item("dp-3", budgetDoc("shop-weekly", ""))}})
		assert.Equal(t, []string{"support-llm-monthly"}, names(wso2))
		assert.Equal(t, []string{"shop-weekly", "support-llm-monthly"}, names(acme))

		// A gateway cannot push for another organization's gateway or under another's credential.
		_, err := sync.Sync(ctx, acme.gatewayID.String(), wso2.ouID, weekly)
		assert.ErrorIs(t, err, utils.ErrGatewayNotFound)
	})

	t.Run("each organization has its own price catalog", func(t *testing.T) {
		pricing := NewPricingService(repositories.NewModelPriceRepository(gdb))
		prices := repositories.NewModelPriceRepository(gdb)
		catalog := func(org exchangeOrg) map[string]string {
			rows, total, err := prices.List(ctx, org.ouID, repositories.ModelPriceFilter{Limit: 100})
			require.NoError(t, err)
			require.EqualValues(t, len(rows), total)
			out := map[string]string{}
			for _, r := range rows {
				out[r.Model] = *r.InputPerMillion
			}
			return out
		}
		save := func(org exchangeOrg, file string) PricingSaved {
			saved, err := pricing.Save(ctx, org.ouID, []byte(file))
			require.NoError(t, err)
			return saved
		}

		save(wso2, `{"gpt-4.1": {"provider": "openai", "input_cost_per_token": 2e-06}}`)
		save(acme, `{"gpt-4.1": {"provider": "azure", "input_cost_per_token": 2.2e-06}, "o3": {"provider": "azure", "input_cost_per_token": 2e-06}}`)
		assert.Equal(t, map[string]string{"gpt-4.1": "2.00"}, catalog(wso2))
		assert.Equal(t, map[string]string{"gpt-4.1": "2.20", "o3": "2.00"}, catalog(acme))

		// Within an organization the last push wins, and a second gateway's models join the first's.
		saved := save(wso2, `{"gpt-4.1": {"provider": "openai", "input_cost_per_token": 3e-06}, "claude-sonnet-4-5": {"provider": "anthropic", "input_cost_per_token": 3e-06}}`)
		assert.Equal(t, 1, saved.Added)
		assert.Equal(t, 1, saved.Updated)
		assert.Equal(t, map[string]string{"gpt-4.1": "3.00", "claude-sonnet-4-5": "3.00"}, catalog(wso2))
		assert.Equal(t, map[string]string{"gpt-4.1": "2.20", "o3": "2.00"}, catalog(acme), "the other organization's catalog did not move")
	})
}

// Two senders of one organization report increments of the same combination; resends are
// acknowledged as duplicates and add nothing; the report is the sum; the same source id in another
// organization never mixes in.
func TestGatewayExchange_CostIncrementsAreAcknowledgedAndSummed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	wso2, acme := newExchangeOrg(t), newExchangeOrg(t)
	svc := newExchangeCostService(now)
	const srcA, srcB = "3f2b8c1e-9d4a-4e0b-8a57-6c1d2e3f4a5b", "9a1c7d20-55e4-4b0f-b3c1-0d6e8f2a7b41"
	row := func(cost string, missing int64) models.ReportedCostUsage { return juneCost(costKey1, cost, missing, 0) }

	assert.Equal(t, &models.CostAck{Source: srcA, Seq: 1, Status: "applied", Applied: 1}, wso2.reportCost(t, svc, srcA, 1, row("10.00", 1)))
	assert.Equal(t, &models.CostAck{Source: srcB, Seq: 1, Status: "applied", Applied: 1}, wso2.reportCost(t, svc, srcB, 1, row("4.50", 2)))
	assert.Equal(t, &models.CostAck{Source: srcA, Seq: 2, Status: "applied", Applied: 2, Skipped: 1}, wso2.reportCost(t, svc, srcA, 2, row("2.00", 0), row("1.00", 0), row("-1", 0)))
	assert.Equal(t, &models.CostAck{Source: srcA, Seq: 2, Status: "duplicate"}, wso2.reportCost(t, svc, srcA, 2, row("2.00", 0), row("1.00", 0)), "the ack was lost: the resend adds nothing")
	assert.Equal(t, &models.CostAck{Source: srcA, Seq: 1, Status: "duplicate"}, wso2.reportCost(t, svc, srcA, 1, row("10.00", 1)))
	assert.Equal(t, &models.CostAck{Source: srcA, Seq: 1, Status: "applied", Applied: 1}, acme.reportCost(t, svc, srcA, 1, row("3.00", 0)), "same source id, another organization")

	costs := repositories.NewCostUsageRepository(db.GetDB())
	rows, err := costs.Since(ctx, wso2.ouID, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, rows, 1, "one row per combination, whatever the senders")
	assert.Equal(t, "17.5", rows[0].Cost)

	costSvc := NewCostService(costs).(*costService)
	costSvc.now = func() time.Time { return now }
	report, err := costSvc.Costs(ctx, wso2.ouID, "wso2", "", nil)
	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Equal(t, "17.50", report.CostByGroup[0].Cost)
	assert.EqualValues(t, 3, report.CostByGroup[0].UnpricedRequests.MissingPrice)

	other, err := costSvc.Costs(ctx, acme.ouID, "acme", "", nil)
	require.NoError(t, err)
	assert.Equal(t, "3.00", other.CostByGroup[0].Cost)
}

// A database that fails sends no acknowledgement and changes nothing; the same batch sent again
// afterwards is applied once.
func TestGatewayExchange_AFailedCommitSendsNoAckAndTheRetryAppliesOnce(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	org := newExchangeOrg(t)
	gdb := db.GetDB()
	svc := newExchangeCostService(now)
	require.NotNil(t, org.reportCost(t, svc, "s", 1, juneCost(costKey1, "1.00", 0, 0)))

	// A connection-level failure: the context is already cancelled.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	payload := json.RawMessage(`{"source":"s","seq":2,"rows":[{"month":"2026-06-01","costKey":"` + costKey1 + `","llmProvider":"openai","cost":"5","missingPriceRequests":0,"usageUnavailableRequests":0}]}`)
	var replies int
	svc.HandleGatewayMessage(canceled, org.gatewayID.String(), payload, func(any) error { replies++; return nil })
	assert.Zero(t, replies, "no ack when the commit did not happen")
	var cost string
	require.NoError(t, gdb.Raw(`SELECT cost FROM cost_usages WHERE ou_id = ?`, org.ouID).Scan(&cost).Error)
	assert.Equal(t, "1", cost)

	svc.HandleGatewayMessage(ctx, org.gatewayID.String(), payload, func(any) error { replies++; return nil })
	assert.Equal(t, 1, replies)
	require.NoError(t, gdb.Raw(`SELECT cost FROM cost_usages WHERE ou_id = ?`, org.ouID).Scan(&cost).Error)
	assert.Equal(t, "6", cost)
}
