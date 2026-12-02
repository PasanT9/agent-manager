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
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

var (
	usageGatewayWSO2 = &models.Gateway{UUID: uuid.MustParse("0192f4c1-3333-7000-8000-000000000001"), OUID: "ou-wso2"}
	usageGatewayAcme = &models.Gateway{UUID: uuid.MustParse("0192f4c1-3333-7000-8000-000000000002"), OUID: "ou-acme"}

	usageID1 = "0192f4c1-4444-7000-8000-000000000001"
	usageID2 = "0192f4c1-4444-7000-8000-000000000002"
)

// usageFixture is a usage service over mocked stores: budgets by organization and name, and a log of
// what was written.
type usageFixture struct {
	svc *budgetUsageService
	now time.Time

	budgets   map[string]uuid.UUID // "<ou>/<name>" -> id
	usageLog  [][]models.BudgetUsage
	periodCut []string // "<budget id>@<date>" per DeletePeriodsBefore
	hooked    repositories.BudgetUsageChangeHook
	gatewayQ  int

	failUsage, failBudgetLoad bool
}

func newUsageFixture(t *testing.T) *usageFixture {
	t.Helper()
	f := &usageFixture{
		now:     time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC),
		budgets: map[string]uuid.UUID{},
	}
	f.budgets["ou-wso2/support-llm-monthly"] = uuid.MustParse("0192f4c1-6666-7000-8000-000000000001")
	f.budgets["ou-wso2/shop-daily"] = uuid.MustParse("0192f4c1-6666-7000-8000-000000000002")
	f.budgets["ou-acme/support-llm-monthly"] = uuid.MustParse("0192f4c1-6666-7000-8000-000000000003")

	budgetRepo := &repomocks.BudgetRepositoryMock{
		GetFunc: func(_ context.Context, ouID, name string) (*models.Budget, error) {
			if f.failBudgetLoad {
				return nil, errors.New("connection reset")
			}
			id, ok := f.budgets[ouID+"/"+name]
			if !ok {
				return nil, utils.ErrBudgetNotFound
			}
			return &models.Budget{ID: id, OUID: ouID, Name: name}, nil
		},
	}
	usageRepo := &repomocks.BudgetUsageRepositoryMock{
		RecordFunc: func(_ context.Context, rows []models.BudgetUsage, hook repositories.BudgetUsageChangeHook) error {
			if f.failUsage {
				return errors.New("deadlock detected")
			}
			f.hooked = hook
			f.usageLog = append(f.usageLog, rows)
			return nil
		},
		DeletePeriodsBeforeFunc: func(_ context.Context, id uuid.UUID, before time.Time) (int64, error) {
			f.periodCut = append(f.periodCut, id.String()+"@"+before.Format(time.DateOnly))
			return 1, nil
		},
	}
	gatewayRepo := &repomocks.GatewayRepositoryMock{
		GetByUUIDFunc: func(id string) (*models.Gateway, error) {
			f.gatewayQ++
			for _, g := range []*models.Gateway{usageGatewayWSO2, usageGatewayAcme} {
				if g.UUID.String() == id {
					return g, nil
				}
			}
			return nil, gorm.ErrRecordNotFound
		},
	}
	f.svc = NewBudgetUsageService(budgetRepo, usageRepo, gatewayRepo, nil, time.Hour).(*budgetUsageService)
	f.svc.now = func() time.Time { return f.now }
	return f
}

func (f *usageFixture) send(t *testing.T, gw *models.Gateway, msg models.BudgetUsageMessage) {
	t.Helper()
	payload, err := json.Marshal(msg)
	require.NoError(t, err)
	f.svc.HandleGatewayMessage(context.Background(), gw.UUID.String(), payload, nil)
}

func monthlyUsage(spent string, unpriced int64) models.ReportedBudgetUsage {
	return models.ReportedBudgetUsage{
		Budget: "support-llm-monthly", PeriodStart: "2026-06-01", UsageUUID: usageID1,
		Usage: map[string]string{"agent": "online-shop/returns-bot"}, Spent: spent, UnpricedRequests: unpriced,
	}
}

func TestBudgetUsageService_BeforeStartTheMessageIsWrittenInline(t *testing.T) {
	f := newUsageFixture(t)

	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("12.50", 3)}})

	require.Len(t, f.usageLog, 1)
	require.Len(t, f.usageLog[0], 1)
	row := f.usageLog[0][0]
	assert.Equal(t, f.budgets["ou-wso2/support-llm-monthly"], row.BudgetID)
	assert.Equal(t, uuid.MustParse(usageID1), row.BudgetUsageID)
	assert.Equal(t, "ou-wso2", row.OUID, "the gateway's organization")
	assert.Equal(t, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), row.PeriodStart)
	assert.Equal(t, "12.50", row.Spent)
	assert.EqualValues(t, 3, row.UnpricedRequests)
	assert.Equal(t, map[string]string{"project": "online-shop", "agent": "returns-bot"}, row.Usage,
		"the agent label project/agent is split")
}

func TestBudgetUsageService_OrganizationIsTheGatewaysNotTheMessages(t *testing.T) {
	f := newUsageFixture(t)
	// Both organizations have a budget of this name; each gateway's report lands on its own.
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("12.50", 0)}})
	f.send(t, usageGatewayAcme, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("99.00", 0)}})
	// A budget only the other organization has is unknown to this one.
	f.send(t, usageGatewayAcme, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{{
		Budget: "shop-daily", PeriodStart: "2026-06-17", UsageUUID: usageID2, Spent: "1.00",
	}}})

	require.Len(t, f.usageLog, 2)
	assert.Equal(t, f.budgets["ou-wso2/support-llm-monthly"], f.usageLog[0][0].BudgetID)
	assert.Equal(t, "ou-wso2", f.usageLog[0][0].OUID)
	assert.Equal(t, f.budgets["ou-acme/support-llm-monthly"], f.usageLog[1][0].BudgetID)
	assert.Equal(t, "ou-acme", f.usageLog[1][0].OUID)
	assert.Equal(t, "99.00", f.usageLog[1][0].Spent)
}

func TestBudgetUsageService_InvalidRowsAreSkippedAndTheRestApplied(t *testing.T) {
	f := newUsageFixture(t)
	good := monthlyUsage("12.50", 0)
	bad := func(mutate func(*models.ReportedBudgetUsage)) models.ReportedBudgetUsage {
		u := monthlyUsage("1.00", 0)
		u.UsageUUID = usageID2
		mutate(&u)
		return u
	}

	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{
		bad(func(u *models.ReportedBudgetUsage) { u.UsageUUID = "not-a-uuid" }),
		bad(func(u *models.ReportedBudgetUsage) { u.PeriodStart = "June 2026" }),
		bad(func(u *models.ReportedBudgetUsage) { u.Spent = "-0.01" }),
		bad(func(u *models.ReportedBudgetUsage) { u.Spent = "twelve" }),
		bad(func(u *models.ReportedBudgetUsage) { u.UnpricedRequests = -1 }),
		bad(func(u *models.ReportedBudgetUsage) { u.Budget = "deleted-budget" }),
		good,
	}})

	require.Len(t, f.usageLog, 1)
	require.Len(t, f.usageLog[0], 1, "only the valid row of a known budget")
	assert.Equal(t, "12.50", f.usageLog[0][0].Spent)
}

func TestBudgetUsageService_AMalformedPayloadOrUnknownGatewayWritesNothing(t *testing.T) {
	f := newUsageFixture(t)

	f.svc.HandleGatewayMessage(context.Background(), usageGatewayWSO2.UUID.String(), json.RawMessage(`{"usages": "many"}`), nil)
	f.svc.HandleGatewayMessage(context.Background(), uuid.NewString(), json.RawMessage(`{"usages": []}`), nil)

	assert.Empty(t, f.usageLog)
}

func TestBudgetUsageService_HigherTotalWinsWhileHeld(t *testing.T) {
	f := newUsageFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })

	// A gateway's running total, a repeat, a late lower one from a lagging gateway, then a higher one
	// for the same usage and period; another period and another usage stay apart.
	for _, u := range []models.ReportedBudgetUsage{monthlyUsage("10.00", 2), monthlyUsage("10.00", 2), monthlyUsage("7.25", 1), monthlyUsage("12.50", 1)} {
		f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{u}})
	}
	other := monthlyUsage("3.00", 0)
	other.UsageUUID = usageID2
	lastMonth := monthlyUsage("400.00", 9)
	lastMonth.PeriodStart = "2026-05-01"
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{other, lastMonth}})
	assert.Empty(t, f.usageLog, "held until the flush; no database work per message")

	f.svc.writePending(context.Background())

	require.Len(t, f.usageLog, 1, "one write for everything held")
	spent := map[string]string{}
	for _, r := range f.usageLog[0] {
		spent[r.BudgetUsageID.String()+"@"+r.PeriodStart.Format(time.DateOnly)] = r.Spent
	}
	assert.Equal(t, map[string]string{
		usageID1 + "@2026-06-01": "12.50",
		usageID2 + "@2026-06-01": "3.00",
		usageID1 + "@2026-05-01": "400.00",
	}, spent)
	for _, r := range f.usageLog[0] {
		if r.BudgetUsageID.String() == usageID1 && r.PeriodStart.Month() == time.June {
			assert.EqualValues(t, 2, r.UnpricedRequests, "the higher counter too")
		}
	}
}

func TestBudgetUsageService_UnwrittenTotalsAreHeldAgainAndKeepTheHigher(t *testing.T) {
	f := newUsageFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("20.00", 4)}})

	f.failUsage = true
	f.svc.writePending(context.Background())
	require.Empty(t, f.usageLog)

	// A lower report arrives meanwhile; the failed write must not lose the total it held.
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("15.00", 2)}})
	f.failUsage = false
	f.svc.writePending(context.Background())

	require.Len(t, f.usageLog, 1)
	assert.Equal(t, "20.00", f.usageLog[0][0].Spent)
	assert.EqualValues(t, 4, f.usageLog[0][0].UnpricedRequests)
}

func TestBudgetUsageService_AFailedBudgetLookupHoldsTheTotals(t *testing.T) {
	f := newUsageFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("20.00", 0)}})

	f.failBudgetLoad = true
	f.svc.writePending(context.Background())
	assert.Empty(t, f.usageLog)

	f.failBudgetLoad = false
	f.svc.writePending(context.Background())
	require.Len(t, f.usageLog, 1)
	assert.Equal(t, "20.00", f.usageLog[0][0].Spent)
}

func TestBudgetUsageService_StopWritesWhatIsHeld(t *testing.T) {
	f := newUsageFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("20.00", 0)}})

	require.NoError(t, f.svc.Stop())

	require.Len(t, f.usageLog, 1)
	assert.NoError(t, f.svc.Stop(), "stopping twice is harmless")
}

func TestBudgetUsageService_GatewayOrganizationIsLookedUpOnce(t *testing.T) {
	f := newUsageFixture(t)

	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{})
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{})

	assert.Equal(t, 1, f.gatewayQ)
}

func TestBudgetUsageService_RetentionDeletesEarlierPeriodsOncePerPeriod(t *testing.T) {
	f := newUsageFixture(t)
	id := f.budgets["ou-wso2/support-llm-monthly"].String()

	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("1.00", 0)}})
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("2.00", 0)}})
	assert.Equal(t, []string{id + "@2026-06-01"}, f.periodCut, "the first write of the period only")

	// A report of an earlier period (a lagging gateway) deletes nothing.
	old := monthlyUsage("9.00", 0)
	old.PeriodStart = "2026-05-01"
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{old}})
	assert.Len(t, f.periodCut, 1)

	// The next period's first write removes the one before.
	next := monthlyUsage("0.50", 0)
	next.PeriodStart = "2026-07-01"
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{next}})
	assert.Equal(t, []string{id + "@2026-06-01", id + "@2026-07-01"}, f.periodCut)
}

func TestBudgetUsageService_ChangeHookReachesTheUsageWrite(t *testing.T) {
	f := newUsageFixture(t)
	called := 0
	f.svc.onChange = func(context.Context, *gorm.DB, repositories.BudgetUsageChange) error { called++; return nil }

	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: []models.ReportedBudgetUsage{monthlyUsage("1.00", 0)}})

	require.NotNil(t, f.hooked)
	require.NoError(t, f.hooked(context.Background(), nil, repositories.BudgetUsageChange{}))
	assert.Equal(t, 1, called)
}

func TestNewConfiguredBudgetUsageService_NoFlushIntervalMeansTwoSeconds(t *testing.T) {
	svc := NewBudgetUsageService(nil, nil, nil, nil, 0).(*budgetUsageService)

	assert.Equal(t, 2*time.Second, svc.flush)
}

func TestBudgetUsageService_ValuesOverTheColumnLimitsAreSkippedAtIngest(t *testing.T) {
	f := newUsageFixture(t)
	long := func(n int) string { return strings.Repeat("a", n) }
	badUsage := func(mod func(u *models.ReportedBudgetUsage)) models.ReportedBudgetUsage {
		u := monthlyUsage("9.00", 0)
		u.UsageUUID = usageID2
		mod(&u)
		return u
	}
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{
		Usages: []models.ReportedBudgetUsage{
			monthlyUsage("7.50", 0),
			badUsage(func(u *models.ReportedBudgetUsage) { u.Spent = "0." + long(40) }),
			badUsage(func(u *models.ReportedBudgetUsage) { u.Usage = map[string]string{"agent": long(64) + "/bot"} }),
			badUsage(func(u *models.ReportedBudgetUsage) { u.Usage = map[string]string{"user": long(256)} }),
			badUsage(func(u *models.ReportedBudgetUsage) { u.Usage = map[string]string{"user": "a\x00b"} }),
			badUsage(func(u *models.ReportedBudgetUsage) { u.Budget = long(256) }),
			badUsage(func(u *models.ReportedBudgetUsage) { u.UnpricedRequests = -1 }),
		},
	})
	require.Len(t, f.usageLog, 1)
	require.Len(t, f.usageLog[0], 1)
	assert.Equal(t, "7.50", f.usageLog[0][0].Spent)

	// The limits themselves are valid.
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{
		Usages: []models.ReportedBudgetUsage{badUsage(func(u *models.ReportedBudgetUsage) {
			u.Spent, u.Usage = "1"+strings.Repeat("0", 31), map[string]string{"agent": long(63) + "/" + long(63), "user": long(255)}
		})},
	})
	assert.Len(t, f.usageLog, 2)
}

func TestBudgetUsageService_ARowTheDatabaseRejectsIsDroppedAndTheRestIsWritten(t *testing.T) {
	f := newUsageFixture(t)
	// The store rejects any batch holding the poison usage and cost, as PostgreSQL does for a value
	// its column cannot hold.
	data := &pgconn.PgError{Code: "22001", Message: "value too long for type character varying(63)"}
	poisonUsage := uuid.MustParse(usageID2)
	var usageCalls int
	f.svc.usageRepo = &repomocks.BudgetUsageRepositoryMock{
		RecordFunc: func(_ context.Context, rows []models.BudgetUsage, _ repositories.BudgetUsageChangeHook) error {
			usageCalls++
			for _, r := range rows {
				if r.BudgetUsageID == poisonUsage {
					return data
				}
			}
			f.usageLog = append(f.usageLog, rows)
			return nil
		},
		DeletePeriodsBeforeFunc: func(context.Context, uuid.UUID, time.Time) (int64, error) { return 0, nil },
	}
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })

	var usages []models.ReportedBudgetUsage
	for i := range 6 {
		u := monthlyUsage("1.00", 0)
		u.UsageUUID = uuid.NewString()
		if i == 3 {
			u.UsageUUID = usageID2
		}
		usages = append(usages, u)
	}
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: usages})
	f.svc.writePending(context.Background())

	var nUsage int
	for _, b := range f.usageLog {
		nUsage += len(b)
	}
	assert.Equal(t, 5, nUsage)

	// The poison rows are not held for another flush.
	usageCalls = 0
	f.svc.writePending(context.Background())
	assert.Zero(t, usageCalls)
}

func TestBudgetUsageService_ATransientErrorWhileIsolatingKeepsTheUnwrittenRows(t *testing.T) {
	data := &pgconn.PgError{Code: "23514", Message: "check constraint"}
	rows := []int{1, 2, 3, 4}
	var written, dropped []int
	// 1 is poison; the connection fails when 3 and 4 are written.
	left := writeIsolating(rows, func(batch []int) error {
		for _, r := range batch {
			if r == 1 {
				return data
			}
		}
		for _, r := range batch {
			if r >= 3 {
				return errors.New("connection reset by peer")
			}
		}
		written = append(written, batch...)
		return nil
	}, func(r int, _ error) { dropped = append(dropped, r) })
	assert.Equal(t, []int{1}, dropped)
	assert.Equal(t, []int{2}, written)
	assert.Equal(t, []int{3, 4}, left)
}

func TestIsDataError(t *testing.T) {
	assert.True(t, isDataError(&pgconn.PgError{Code: "22021"}))
	assert.True(t, isDataError(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "23505"})))
	assert.False(t, isDataError(&pgconn.PgError{Code: "40P01"})) // deadlock
	assert.False(t, isDataError(&pgconn.PgError{Code: "08006"})) // connection failure
	assert.False(t, isDataError(errors.New("connection reset")))
	assert.False(t, isDataError(nil))
}

func TestLogLimiter_OneLinePerIntervalAndTheCountHeldBack(t *testing.T) {
	var l logLimiter
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	ok, held := l.allow(now)
	assert.True(t, ok)
	assert.Zero(t, held)
	for range 3 {
		ok, _ = l.allow(now.Add(time.Second))
		assert.False(t, ok)
	}
	ok, held = l.allow(now.Add(skippedLogEvery))
	assert.True(t, ok)
	assert.Equal(t, 3, held)
}

func TestBudgetUsageService_StartAndStopLogOneLineEach(t *testing.T) {
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	f := newUsageFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	assert.Equal(t, 1, strings.Count(buf.String(), "Budget usage writer started"))
	assert.Contains(t, buf.String(), "flushInterval=1h0m0s")
	require.NoError(t, f.svc.Stop())
	assert.Equal(t, 1, strings.Count(buf.String(), "Budget usage writer stopped"))
}

func TestCheckText_RejectsWhatPostgreSQLRejects(t *testing.T) {
	assert.NoError(t, checkText("model", "gpt-4.1", 255, true))
	assert.Error(t, checkText("model", "gpt\x00", 255, true))
	assert.Error(t, checkText("model", "gpt\xff", 255, true)) // not UTF-8; JSON cannot carry it, but the check is the last line
	assert.Error(t, checkText("model", "  ", 255, true))
	assert.NoError(t, checkText("model", "", 255, false))
	err := checkText("model", "secret-"+strings.Repeat("a", 300), 255, true)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret", "an error names a length, never the value")
}

// The gateway's fixed fields are packed into the dimensions, keyed by the REST names; empty and
// blank ones leave no key, and llmProvider is kept exactly as reported.
// checkCostDimensions guards the shape of the stored object: known keys only, at most 16.
// A source is trimmed and stored on the row; empty or blank is the legacy shared source.
// Totals of one combination reported by two sources are two rows; a source's own reports merge
// with the higher kept, per field.
// A row with a bad source is skipped like any bad row; the others of the report are kept.
// The same source id in two organizations never mixes.
func TestCheckAmount_OnlyCanonicalNonNegativeDecimals(t *testing.T) {
	for _, ok := range []string{"0", "5", "0.5", "10", "123456.789012", "0.000000000001", "1" + strings.Repeat("0", 31)} {
		assert.NoError(t, checkAmount(ok, 0), ok)
	}
	for name, bad := range map[string]string{
		"plus": "+5", "fraction": "1/3", "hex": "0x10", "exponent": "1e100", "huge exponent": "1e1000000000",
		"leading space": " 5", "trailing space": "5 ", "trailing point": "5.", "leading point": ".5", "negative": "-1",
		"padded": "00.5", "empty": "", "NaN": "NaN", "13 decimals": "0.1234567890123", "comma": "1,5",
		"underscore": "1_000", "over 32 characters": "1" + strings.Repeat("0", 32),
	} {
		err := checkAmount(bad, 0)
		require.Error(t, err, name)
		if bad != "" && len(bad) < 30 {
			assert.NotContains(t, err.Error(), bad, "the error never carries the value: "+name)
		}
	}
}

func TestBudgetUsageService_NonCanonicalAmountsSkipTheRowAndTheRestApplies(t *testing.T) {
	f := newUsageFixture(t)
	badSpent := []string{"+5", "1/3", "0x10", "1e100", " 5", "5.", ".5", "-1", "00.5", ""}
	usages := []models.ReportedBudgetUsage{monthlyUsage("12.50", 0)}
	for _, v := range badSpent {
		u := monthlyUsage(v, 0)
		u.UsageUUID = uuid.NewString()
		usages = append(usages, u)
	}
	f.send(t, usageGatewayWSO2, models.BudgetUsageMessage{Usages: usages})

	require.Len(t, f.usageLog, 1)
	require.Len(t, f.usageLog[0], 1)
	assert.Equal(t, "12.50", f.usageLog[0][0].Spent)
}
