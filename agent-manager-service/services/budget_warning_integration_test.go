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
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/events"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
)

// warningOrg is an organization with a control-plane budget that warns at 50% and 80% of
// 1000.00 a month, to two of the organization's notification channels, over the real repositories.
type warningOrg struct {
	ouID         string
	budget       *models.Budget
	usageID      uuid.UUID
	destinations map[string]uuid.UUID
	usage        repositories.BudgetUsageRepository
	hook         repositories.BudgetUsageChangeHook
}

func newWarningOrg(t *testing.T) *warningOrg {
	t.Helper()
	gdb := db.GetDB()
	ctx := context.Background()
	o := &warningOrg{
		ouID: "ou-" + uuid.NewString()[:8], usageID: uuid.New(), destinations: map[string]uuid.UUID{},
		usage: repositories.NewBudgetUsageRepository(gdb),
	}
	eventRepo := repositories.NewEventRepository(gdb)
	for _, name := range []string{"finance-slack", "platform-oncall"} {
		d := &models.EventDestination{
			ID: uuid.New(), OUID: o.ouID, Name: name, Kind: models.DestinationKindWebhook,
			Config: json.RawMessage(`{"url":"https://hooks.example.com/` + name + `"}`), SecretEncrypted: []byte("secret"),
			Availability: models.DestinationAvailableOrg, Projects: []string{},
		}
		require.NoError(t, eventRepo.CreateDestination(ctx, d))
		o.destinations[name] = d.ID
	}
	o.budget = &models.Budget{
		OUID: o.ouID, Name: "support-llm-monthly", Origin: models.BudgetOriginControlPlane, CreatedBy: "alice@wso2.com",
		Configuration: models.BudgetConfig{
			DisplayName: "Support LLM spend", Status: models.BudgetStatusActive,
			Limit:      models.BudgetLimit{Amount: "1000.00", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock},
			Filters:    []models.BudgetFilter{},
			Exemptions: []models.BudgetExemption{},
			Warnings:   &models.BudgetWarnings{Thresholds: []int32{50, 80}, Channels: []string{"finance-slack", "platform-oncall"}},
		},
	}
	require.NoError(t, repositories.NewBudgetRepository(gdb).CreateForControlPlane(ctx, o.budget))
	t.Cleanup(func() {
		gdb.Exec(`DELETE FROM event_deliveries WHERE ou_id = ?`, o.ouID)
		gdb.Exec(`DELETE FROM budgets WHERE ou_id = ?`, o.ouID)
		gdb.Exec(`DELETE FROM event_destinations WHERE ou_id = ?`, o.ouID)
	})
	warnings := NewBudgetWarningService(
		repositories.NewBudgetWarningRepository(), eventRepo, nil,
		func(context.Context, string) (string, error) { return "wso2", nil },
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	o.hook = NewBudgetUsageChangeHook(warnings)
	return o
}

// report writes a total for the period through the usage repository, with the warning hook.
func (o *warningOrg) report(t *testing.T, hook repositories.BudgetUsageChangeHook, period time.Time, spent string) error {
	t.Helper()
	return o.usage.Record(context.Background(), []models.BudgetUsage{{
		BudgetID: o.budget.ID, BudgetUsageID: o.usageID, OUID: o.ouID,
		Usage: map[string]string{}, PeriodStart: period, Spent: spent,
	}}, hook)
}

type warningRow struct {
	EventID       string
	DestinationID uuid.UUID
	Status        string
	Payload       json.RawMessage
}

func (o *warningOrg) deliveries(t *testing.T) []warningRow {
	t.Helper()
	var rows []warningRow
	require.NoError(t, db.GetDB().Raw(
		`SELECT event_id, destination_id, status, payload FROM event_deliveries
		 WHERE ou_id = ? AND event_type = ? ORDER BY event_id, destination_id`,
		o.ouID, events.TypeBudgetThresholdCrossed).Scan(&rows).Error)
	return rows
}

func (o *warningOrg) storedSpent(t *testing.T) []string {
	t.Helper()
	var spent []string
	require.NoError(t, db.GetDB().Raw(`SELECT spent FROM budget_usages WHERE budget_id = ? ORDER BY period_start`, o.budget.ID).Scan(&spent).Error)
	return spent
}

func november() time.Time { return time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC) }

func TestBudgetWarning_RowsAreWrittenInTheUsageTransactionAndRollBackWithIt(t *testing.T) {
	o := newWarningOrg(t)
	failAfterQueueing := errors.New("commit refused")
	failing := func(ctx context.Context, tx *gorm.DB, c repositories.BudgetUsageChange) error {
		if err := o.hook(ctx, tx, c); err != nil {
			return err
		}
		// The warning's rows are in the transaction now: it sees them before it ends.
		var queued int64
		require.NoError(t, tx.Raw(`SELECT count(*) FROM event_deliveries WHERE ou_id = ?`, o.ouID).Scan(&queued).Error)
		assert.EqualValues(t, 2, queued, "the 50% warning to both channels, written before the commit")
		return failAfterQueueing
	}

	err := o.report(t, failing, november(), "600.00")

	require.ErrorIs(t, err, failAfterQueueing)
	assert.Empty(t, o.storedSpent(t), "the spend was not stored")
	assert.Empty(t, o.deliveries(t), "and neither were the warnings")

	// Reported again, the same crossing is found again and warns.
	require.NoError(t, o.report(t, o.hook, november(), "600.00"))
	assert.Equal(t, []string{"600.00"}, o.storedSpent(t))
	assert.Len(t, o.deliveries(t), 2)
}

func TestBudgetWarning_CrossingTwoThresholdsInOneUpdateQueuesEachOncePerChannel(t *testing.T) {
	o := newWarningOrg(t)

	require.NoError(t, o.report(t, o.hook, november(), "820.40"))

	rows := o.deliveries(t)
	require.Len(t, rows, 4, "2 thresholds x 2 channels")
	perEvent := map[string][]uuid.UUID{}
	for _, r := range rows {
		assert.Equal(t, models.EventDeliveryPending, r.Status)
		perEvent[r.EventID] = append(perEvent[r.EventID], r.DestinationID)
	}
	prefix := "budget:" + o.budget.ID.String() + ":2026-11-01:" + o.usageID.String() + ":"
	require.Len(t, perEvent, 2)
	for _, at := range []string{"500.00", "800.00"} {
		assert.ElementsMatch(t, []uuid.UUID{o.destinations["finance-slack"], o.destinations["platform-oncall"]}, perEvent[prefix+at])
	}
	var e events.Event
	require.NoError(t, json.Unmarshal(rows[len(rows)-1].Payload, &e))
	assert.Equal(t, "wso2", e.OrgHandle)
	assert.Equal(t, "Support LLM spend", e.Data.(map[string]any)["displayName"])
}

func TestBudgetWarning_ARepeatedOrLowerReportQueuesNothingMore(t *testing.T) {
	o := newWarningOrg(t)
	require.NoError(t, o.report(t, o.hook, november(), "820.40"))
	before := len(o.deliveries(t))

	require.NoError(t, o.report(t, o.hook, november(), "820.40"))
	require.NoError(t, o.report(t, o.hook, november(), "700.00"))
	require.NoError(t, o.report(t, o.hook, november(), "950.00"))

	assert.Len(t, o.deliveries(t), before)
	assert.Equal(t, []string{"950.00"}, o.storedSpent(t))
}

func TestBudgetWarning_ALaterPeriodWarnsAgain(t *testing.T) {
	o := newWarningOrg(t)
	require.NoError(t, o.report(t, o.hook, november(), "820.40"))
	require.Len(t, o.deliveries(t), 4)

	require.NoError(t, o.report(t, o.hook, time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC), "510.00"))

	rows := o.deliveries(t)
	require.Len(t, rows, 6, "December's 50% to both channels, on top of November's four")
	december := 0
	for _, r := range rows {
		if strings.Contains(r.EventID, ":2026-12-01:") {
			december++
		}
	}
	assert.Equal(t, 2, december)
}

func TestBudgetWarning_AChannelThatDoesNotResolveQueuesNothingAndTheSpendIsStored(t *testing.T) {
	o := newWarningOrg(t)
	require.NoError(t, db.GetDB().Exec(`DELETE FROM event_destinations WHERE ou_id = ?`, o.ouID).Error)

	require.NoError(t, o.report(t, o.hook, november(), "600.00"))

	assert.Empty(t, o.deliveries(t))
	assert.Equal(t, []string{"600.00"}, o.storedSpent(t))
}

// A channel is skipped for a budget whose project it is not available to: delivery follows the
// same rule as the check at create, over the real destinations.
func TestBudgetWarning_DeliveryFollowsTheChannelsAvailability(t *testing.T) {
	gdb := db.GetDB()
	ctx := context.Background()
	o := newWarningOrg(t)
	eventRepo := repositories.NewEventRepository(gdb)
	add := func(name, availability string, projects ...string) uuid.UUID {
		d := &models.EventDestination{
			ID: uuid.New(), OUID: o.ouID, Name: name, Kind: models.DestinationKindWebhook,
			Config: json.RawMessage(`{"url":"https://hooks.example.com/` + name + `"}`), SecretEncrypted: []byte("secret"),
			Availability: availability, Projects: append([]string{}, projects...),
		}
		require.NoError(t, eventRepo.CreateDestination(ctx, d))
		return d.ID
	}
	everyone := add("all-hands", models.DestinationAvailableAll)
	shopOnly := add("shop-only", models.DestinationAvailableProjects, "online-shop")
	channels := []string{"finance-slack", "all-hands", "shop-only"}
	repo := repositories.NewBudgetWarningRepository()

	queue := func(project, eventID string) ([]uuid.UUID, []string) {
		t.Helper()
		e := events.New(eventID, events.TypeBudgetThresholdCrossed, events.ScopeOrg, o.ouID, "", "", time.Now())
		var skipped []string
		require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
			_, s, err := repo.QueueDeliveries(ctx, tx, o.ouID, project, channels, e)
			skipped = s
			return err
		}))
		var ids []uuid.UUID
		require.NoError(t, gdb.Raw(`SELECT destination_id FROM event_deliveries WHERE ou_id = ? AND event_id = ?`, o.ouID, eventID).Scan(&ids).Error)
		return ids, skipped
	}

	ids, skipped := queue("", "org-level")
	assert.ElementsMatch(t, []uuid.UUID{o.destinations["finance-slack"], everyone}, ids, "an organization-level warning skips the projects-only channel")
	assert.Equal(t, []string{"shop-only"}, skipped)

	ids, skipped = queue("online-shop", "shop")
	assert.ElementsMatch(t, []uuid.UUID{o.destinations["finance-slack"], everyone, shopOnly}, ids)
	assert.Empty(t, skipped)

	ids, skipped = queue("payments", "payments")
	assert.ElementsMatch(t, []uuid.UUID{o.destinations["finance-slack"], everyone}, ids, "a project the channel does not list")
	assert.Equal(t, []string{"shop-only"}, skipped)
}
