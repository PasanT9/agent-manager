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
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/events"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

var (
	warnBudgetID = uuid.MustParse("0192f4c1-6666-7000-8000-000000000001")
	warnUsageID  = uuid.MustParse("0192f4c1-8888-7000-8000-000000000001")
)

type warningFixture struct {
	budget   *models.Budget
	queued   []events.Event
	channels [][]string
	// projects is the project each queue was asked for; notUsable the channels a queue reports as
	// skipped for the project.
	projects  []string
	notUsable []string
	// resolved is how many destinations a queue reports; the default is one.
	resolved  int
	queueErr  error
	loadErr   error
	handleErr error
	handled   int
	svc       *budgetWarningService
}

func supportBudget(mutate func(*models.BudgetConfig)) *models.Budget {
	cfg := models.BudgetConfig{
		DisplayName: "Support LLM budget",
		Status:      models.BudgetStatusActive,
		Limit:       models.BudgetLimit{Amount: "1000.00", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock},
		Filters:     []models.BudgetFilter{},
		Exemptions:  []models.BudgetExemption{},
		Warnings:    &models.BudgetWarnings{Thresholds: []int32{50, 80}, Channels: []string{"finance-slack", "platform-oncall"}},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return &models.Budget{ID: warnBudgetID, OUID: "ou-wso2", Name: "support-llm-monthly", Origin: models.BudgetOriginControlPlane, Configuration: cfg}
}

func newWarningFixture(b *models.Budget) *warningFixture {
	f := &warningFixture{budget: b, resolved: 1}
	repo := &repomocks.BudgetWarningRepositoryMock{
		BudgetByIDFunc: func(_ context.Context, _ *gorm.DB, ouID string, id uuid.UUID) (*models.Budget, error) {
			if f.loadErr != nil {
				return nil, f.loadErr
			}
			if f.budget == nil || f.budget.OUID != ouID || f.budget.ID != id {
				return nil, utils.ErrBudgetNotFound
			}
			return f.budget, nil
		},
		QueueDeliveriesFunc: func(_ context.Context, _ *gorm.DB, _, project string, channels []string, e events.Event) (int, []string, error) {
			if f.queueErr != nil {
				return 0, nil, f.queueErr
			}
			f.queued = append(f.queued, e)
			f.channels = append(f.channels, channels)
			f.projects = append(f.projects, project)
			return f.resolved, f.notUsable, nil
		},
	}
	lookup := func(_ context.Context, ouID string) (string, error) {
		f.handled++
		if f.handleErr != nil {
			return "", f.handleErr
		}
		return "wso2", nil
	}
	f.svc = NewBudgetWarningService(repo, &repomocks.EventRepositoryMock{}, nil, lookup, slog.New(slog.NewTextHandler(io.Discard, nil))).(*budgetWarningService)
	f.svc.now = func() time.Time { return time.Date(2026, time.November, 17, 9, 0, 0, 0, time.UTC) }
	return f
}

func warnUsage(spent string, usage map[string]string) models.BudgetUsage {
	return models.BudgetUsage{
		BudgetID: warnBudgetID, BudgetUsageID: warnUsageID, OUID: "ou-wso2", Usage: usage,
		PeriodStart: time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC), Spent: spent,
	}
}

func (f *warningFixture) change(before, spent string, usage map[string]string) error {
	return f.svc.OnUsageChange(context.Background(), nil, repositories.BudgetUsageChange{Before: before, After: warnUsage(spent, usage)})
}

func eventData(t *testing.T, e events.Event) map[string]any {
	t.Helper()
	data, ok := e.Data.(map[string]any)
	require.True(t, ok)
	return data
}

func TestBudgetWarning_CrossingTwoThresholdsInOneUpdateQueuesEachOnce(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))

	require.NoError(t, f.change("100.00", "820.40", nil))

	require.Len(t, f.queued, 2)
	assert.Equal(t, "budget:0192f4c1-6666-7000-8000-000000000001:2026-11-01:0192f4c1-8888-7000-8000-000000000001:500.00", f.queued[0].ID)
	assert.Equal(t, "budget:0192f4c1-6666-7000-8000-000000000001:2026-11-01:0192f4c1-8888-7000-8000-000000000001:800.00", f.queued[1].ID)
	assert.Equal(t, []string{"finance-slack", "platform-oncall"}, f.channels[0], "the budget's named channels")
	for _, e := range f.queued {
		assert.Equal(t, events.TypeBudgetThresholdCrossed, e.Name())
		assert.Equal(t, events.ScopeOrg, e.Scope)
		assert.Equal(t, "ou-wso2", e.OrgID)
		assert.Equal(t, "wso2", e.OrgHandle)
		assert.Equal(t, "support-llm-monthly", e.Subject)
	}
	data := eventData(t, f.queued[1])
	assert.Equal(t, "support-llm-monthly", data["budget"])
	assert.Equal(t, "Support LLM budget", data["displayName"])
	assert.Equal(t, "1000.00", data["limit"])
	assert.Equal(t, "block", data["action"])
	assert.Equal(t, int32(80), data["threshold"])
	assert.Equal(t, "820.40", data["spent"])
	assert.Equal(t, "2026-12-01T00:00:00Z", data["resetsAt"])
	assert.Equal(t, map[string]string{}, data["usage"])
	assert.Equal(t, "Budget: Support LLM budget\n"+
		"Reached: 80% of the monthly limit\n"+
		"Spent: $820.40 of $1000.00\n"+
		"Resets: 1 Dec (UTC)\n"+
		"At the limit: requests are blocked", data["message"])
}

func TestBudgetWarning_ARepeatedOrLowerReportQueuesNothing(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))

	require.NoError(t, f.change("820.40", "820.40", nil), "a repeat of the stored total")
	require.NoError(t, f.change("820.40", "900.00", nil), "a rise inside the same band")
	require.NoError(t, f.change("100.00", "499.99", nil), "just under the first threshold")

	assert.Empty(t, f.queued)
}

func TestBudgetWarning_ReachingAThresholdExactlyWarns(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))

	require.NoError(t, f.change("0", "500.00", nil), "a new row's total is taken from 0")

	require.Len(t, f.queued, 1)
	assert.Equal(t, int32(50), eventData(t, f.queued[0])["threshold"])
}

func TestBudgetWarning_ALaterPeriodWarnsAgainUnderANewID(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))
	require.NoError(t, f.change("0", "600.00", nil))
	december := warnUsage("650.00", nil)
	december.PeriodStart = time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

	require.NoError(t, f.svc.OnUsageChange(context.Background(), nil, repositories.BudgetUsageChange{Before: "0", After: december}))

	require.Len(t, f.queued, 2)
	assert.NotEqual(t, f.queued[0].ID, f.queued[1].ID)
	assert.Contains(t, f.queued[1].ID, ":2026-12-01:")
}

func TestBudgetWarning_RaisedLimitGivesNewThresholdAmounts(t *testing.T) {
	f := newWarningFixture(supportBudget(func(c *models.BudgetConfig) { c.Limit.Amount = "2000.00" }))

	require.NoError(t, f.change("820.40", "1050.00", nil))

	require.Len(t, f.queued, 1, "50% of 2000.00 is a new amount, 1000.00, and 80% (1600.00) is not reached")
	assert.Contains(t, f.queued[0].ID, ":1000.00")
}

func TestBudgetWarning_ThresholdsAboveTheLimitWarn(t *testing.T) {
	f := newWarningFixture(supportBudget(func(c *models.BudgetConfig) {
		c.Limit.Action = models.BudgetActionAllow
		c.Warnings.Thresholds = []int32{100, 150}
	}))

	require.NoError(t, f.change("900.00", "1600.00", nil))

	require.Len(t, f.queued, 2)
	assert.Equal(t, int32(150), eventData(t, f.queued[1])["threshold"])
	assert.Contains(t, eventData(t, f.queued[1])["message"], "At the limit: alerts only, requests continue")
}

func TestBudgetWarning_SkipsWhatCannotWarn(t *testing.T) {
	for name, tt := range map[string]struct {
		budget *models.Budget
	}{
		"no warnings": {supportBudget(func(c *models.BudgetConfig) { c.Warnings = nil })},
		"gateway budget without warnings": {func() *models.Budget {
			b := supportBudget(func(c *models.BudgetConfig) { c.Warnings = nil })
			b.Origin = models.BudgetOriginGateway
			return b
		}()},
		"inactive":          {supportBudget(func(c *models.BudgetConfig) { c.Status = models.BudgetStatusInactive })},
		"unreadable amount": {supportBudget(func(c *models.BudgetConfig) { c.Limit.Amount = "a lot" })},
		"no channels":       {supportBudget(func(c *models.BudgetConfig) { c.Warnings.Channels = []string{} })},
		"budget deleted":    {nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWarningFixture(tt.budget)

			require.NoError(t, f.change("0", "5000.00", nil))

			assert.Empty(t, f.queued)
			assert.Zero(t, f.handled, "nothing to send, so no organization lookup")
		})
	}
}

func TestBudgetWarning_AFailedQueueFailsTheHookSoTheUsageWriteRollsBack(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))
	f.queueErr = errors.New("deadlock detected")

	err := f.change("0", "600.00", nil)

	require.Error(t, err)
	assert.ErrorIs(t, err, f.queueErr)
}

func TestBudgetWarning_ABudgetReadFailureFailsTheHookInsteadOfSkippingTheWarning(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))
	f.loadErr = errors.New("connection reset by peer")

	err := f.change("0", "600.00", nil)

	assert.ErrorIs(t, err, f.loadErr)
	assert.NotErrorIs(t, err, utils.ErrBudgetNotFound)
}

func TestBudgetWarning_NoResolvedChannelQueuesNothingAndIsNotAnError(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))
	f.resolved = 0

	require.NoError(t, f.change("0", "600.00", nil))
}

// A warning is delivered for the project of the usage it is about, else the budget's single
// project, else none (an organization-level budget, or one over several projects).
func TestBudgetWarning_DeliveryProject(t *testing.T) {
	projectFilter := func(names ...string) func(*models.BudgetConfig) {
		return func(c *models.BudgetConfig) {
			for _, n := range names {
				c.Filters = append(c.Filters, models.BudgetFilter{Type: models.BudgetTypeProject, ID: &n})
			}
		}
	}
	agentFilter := func(c *models.BudgetConfig) {
		agent, project := "returns-bot", "online-shop"
		c.Filters = []models.BudgetFilter{{Type: models.BudgetTypeAgent, ID: &agent, Project: &project}}
	}
	tests := []struct {
		name   string
		mutate func(*models.BudgetConfig)
		usage  map[string]string
		want   string
	}{
		{"org-level budget", nil, nil, ""},
		{"one project filter", projectFilter("online-shop"), nil, "online-shop"},
		{"agent filter's project", agentFilter, nil, "online-shop"},
		{"two projects, a shared usage", projectFilter("online-shop", "api-platform"), nil, ""},
		{"two projects, the usage names one", projectFilter("online-shop", "api-platform"), map[string]string{"project": "api-platform"}, "api-platform"},
		{"org-level budget split by agent", nil, map[string]string{"project": "online-shop", "agent": "returns-bot"}, "online-shop"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWarningFixture(supportBudget(tt.mutate))

			require.NoError(t, f.change("0", "600.00", tt.usage))

			require.Equal(t, []string{tt.want}, f.projects)
		})
	}
}

func TestBudgetWarning_ASkippedChannelIsLoggedOncePerBudgetProjectAndChannel(t *testing.T) {
	var logged strings.Builder
	f := newWarningFixture(supportBudget(nil))
	f.svc.logger = slog.New(slog.NewTextHandler(&logged, nil))
	f.notUsable = []string{"platform-oncall"}

	require.NoError(t, f.change("0", "820.40", nil)) // two thresholds
	require.NoError(t, f.change("820.40", "950.00", nil))

	require.Len(t, f.queued, 2, "the warning is still queued: the repository skips the channel")
	assert.Equal(t, 1, strings.Count(logged.String(), "not available to its project"), logged.String())
	assert.Contains(t, logged.String(), "platform-oncall")

	f.notUsable = []string{"platform-oncall", "finance-slack"}
	require.NoError(t, f.change("0", "600.00", map[string]string{"project": "online-shop"}))
	assert.Equal(t, 3, strings.Count(logged.String(), "not available to its project"),
		"a new project and a new channel are logged once each: %s", logged.String())
}

func TestBudgetWarning_TheOrganizationHandleIsOnlyALabel(t *testing.T) {
	f := newWarningFixture(supportBudget(nil))
	f.handleErr = errors.New("identity provider unavailable")

	require.NoError(t, f.change("0", "600.00", nil))

	require.Len(t, f.queued, 1)
	assert.Empty(t, f.queued[0].OrgHandle)
}

func TestBudgetWarningMessage(t *testing.T) {
	limit := func(period, action string, blockAt *int32) models.BudgetLimit {
		return models.BudgetLimit{Amount: "250", Period: period, Action: action, BlockAt: blockAt}
	}
	ninety := int32(90)
	resets := time.Date(2026, time.November, 24, 0, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		usage map[string]string
		limit models.BudgetLimit
		want  string
	}{
		"split by agent leaves the project out": {
			map[string]string{"project": "customer-support", "agent": "refund-agent"},
			limit("week", "block", &ninety),
			"Budget: Support agents\nReached: 80% of the weekly limit\nSpent: $201.30 of $250.00\nFor: refund-agent\nResets: 24 Nov (UTC)\nAt the limit: requests are blocked at 90%",
		},
		"split by provider": {
			map[string]string{"llmProvider": "openai"},
			limit("day", "allow", nil),
			"Budget: Support agents\nReached: 80% of the daily limit\nSpent: $201.30 of $250.00\nFor: openai\nResets: 24 Nov (UTC)\nAt the limit: alerts only, requests continue",
		},
		"split by project alone names the project": {
			map[string]string{"project": "customer-support"},
			limit("month", "block", nil),
			"Budget: Support agents\nReached: 80% of the monthly limit\nSpent: $201.30 of $250.00\nFor: customer-support\nResets: 24 Nov (UTC)\nAt the limit: requests are blocked",
		},
	} {
		t.Run(name, func(t *testing.T) {
			spent, _ := new(big.Rat).SetString("201.3")

			assert.Equal(t, tt.want, budgetWarningMessage("Support agents", tt.usage, 80, spent, tt.limit, resets))
		})
	}
}

func TestBudgetPeriodEnd(t *testing.T) {
	start := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC), budgetPeriodEnd(models.BudgetPeriodDay, start))
	assert.Equal(t, time.Date(2026, time.February, 7, 0, 0, 0, 0, time.UTC), budgetPeriodEnd(models.BudgetPeriodWeek, start))
	monthStart := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC), budgetPeriodEnd(models.BudgetPeriodMonth, monthStart))
}

// fakeDeliveryBus records what is put on the delivery queue.
type fakeDeliveryBus struct {
	events.Bus
	queue  string
	keys   []string
	bodies [][]byte
	fail   bool
}

func (b *fakeDeliveryBus) Enqueue(_ context.Context, queue, key string, body []byte) error {
	if b.fail {
		return errors.New("nats: connection closed")
	}
	b.queue = queue
	b.keys = append(b.keys, key)
	b.bodies = append(b.bodies, body)
	return nil
}

func TestBudgetWarning_SweepQueuesEachUnsentDeliveryOnce(t *testing.T) {
	destination := uuid.MustParse("0192f4c1-9999-7000-8000-000000000001")
	e := events.New("budget:b:2026-11-01:u:500.00", events.TypeBudgetThresholdCrossed, events.ScopeOrg, "ou-wso2", "", "", time.Now())
	payload, err := json.Marshal(e)
	require.NoError(t, err)
	unsent := []models.EventDelivery{{EventID: e.ID, DestinationID: destination, Payload: payload}}
	var asked struct {
		eventType     string
		since, before time.Time
	}
	bus := &fakeDeliveryBus{}
	eventRepo := &repomocks.EventRepositoryMock{
		UnsentDeliveriesFunc: func(_ context.Context, eventType string, since, before time.Time, _ int) ([]models.EventDelivery, error) {
			asked.eventType, asked.since, asked.before = eventType, since, before
			return unsent, nil
		},
	}
	s := NewBudgetWarningService(&repomocks.BudgetWarningRepositoryMock{}, eventRepo, bus, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).(*budgetWarningService)
	now := time.Date(2026, time.November, 17, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	s.sweep(context.Background())
	s.sweep(context.Background())

	require.Len(t, bus.keys, 1, "the second sweep finds the delivery still unsent and leaves it")
	assert.Equal(t, events.QueueEventDeliveries, bus.queue)
	assert.Equal(t, e.ID+":"+destination.String(), bus.keys[0])
	assert.Equal(t, events.TypeBudgetThresholdCrossed, asked.eventType)
	assert.Equal(t, now.Add(-eventDeliveryLostAfter), asked.since, "a delivery old enough to count as lost is not queued")
	var job eventDeliveryJob
	require.NoError(t, json.Unmarshal(bus.bodies[0], &job))
	assert.Equal(t, destination.String(), job.DestinationID)
	assert.JSONEq(t, string(payload), string(job.Event))

	now = now.Add(budgetWarningRemember + time.Minute)
	s.sweep(context.Background())
	assert.Len(t, bus.keys, 2, "a job not picked up after the remember period is queued again")
}

func TestBudgetWarning_SweepRetriesAfterAQueueFailure(t *testing.T) {
	e := events.New("budget:b:2026-11-01:u:800.00", events.TypeBudgetThresholdCrossed, events.ScopeOrg, "ou-wso2", "", "", time.Now())
	payload, _ := json.Marshal(e)
	bus := &fakeDeliveryBus{fail: true}
	eventRepo := &repomocks.EventRepositoryMock{
		UnsentDeliveriesFunc: func(context.Context, string, time.Time, time.Time, int) ([]models.EventDelivery, error) {
			return []models.EventDelivery{{EventID: e.ID, DestinationID: uuid.New(), Payload: payload}}, nil
		},
	}
	s := NewBudgetWarningService(&repomocks.BudgetWarningRepositoryMock{}, eventRepo, bus, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).(*budgetWarningService)

	s.sweep(context.Background())
	assert.Empty(t, bus.keys)

	bus.fail = false
	s.sweep(context.Background())
	assert.Len(t, bus.keys, 1)
}
