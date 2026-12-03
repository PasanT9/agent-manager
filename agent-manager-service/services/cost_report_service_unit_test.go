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
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
)

const (
	costKey1 = "0192f4c1-5555-7000-8000-000000000001"
	costKey2 = "0192f4c1-5555-7000-8000-000000000002"
	costSrc  = "3f2b8c1e-9d4a-4e0b-8a57-6c1d2e3f4a5b"
	costSrc2 = "9a1c7d20-55e4-4b0f-b3c1-0d6e8f2a7b41"
)

func juneCost(key, cost string, missing, unavailable int64) models.ReportedCostUsage {
	return models.ReportedCostUsage{
		Source: costSrc, Month: "2026-06-01", CostKey: key, Project: "online-shop", Agent: "returns-bot", APIKey: "ci-key", User: "alice@wso2.com",
		LLMProvider: "openai", Model: "gpt-4.1", Cost: cost, MissingPriceRequests: missing, UsageUnavailableRequests: unavailable,
	}
}

type recordedCosts struct {
	ou   string
	rows []models.CostUsage
}

// costReportFixture is a cost report service over a mocked repository that can fail.
type costReportFixture struct {
	svc *costReportService
	now time.Time

	writes []recordedCosts
	cut    []string // "<ou>@<month>" per DeleteBefore

	fail     error
	gatewayQ int
}

func newCostReportFixture(t *testing.T) *costReportFixture {
	t.Helper()
	f := &costReportFixture{now: time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)}
	repo := &repomocks.CostUsageRepositoryMock{
		RecordFunc: func(_ context.Context, ou string, rows []models.CostUsage) error {
			if f.fail != nil {
				return f.fail
			}
			f.writes = append(f.writes, recordedCosts{ou, rows})
			return nil
		},
		DeleteBeforeFunc: func(_ context.Context, ou string, before time.Time) (int64, error) {
			f.cut = append(f.cut, ou+"@"+before.Format(time.DateOnly))
			return 2, nil
		},
	}
	gateways := &repomocks.GatewayRepositoryMock{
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
	f.svc = NewCostReportService(repo, gateways, time.Hour).(*costReportService)
	f.svc.now = func() time.Time { return f.now }
	return f
}

func (f *costReportFixture) sendRaw(gw *models.Gateway, payload string) {
	f.svc.HandleGatewayMessage(context.Background(), gw.UUID.String(), json.RawMessage(payload))
}

func (f *costReportFixture) send(t *testing.T, gw *models.Gateway, rows ...models.ReportedCostUsage) {
	t.Helper()
	raw := make([]json.RawMessage, len(rows))
	for i, r := range rows {
		b, err := json.Marshal(r)
		require.NoError(t, err)
		raw[i] = b
	}
	payload, err := json.Marshal(models.CostReportMessage{Rows: raw})
	require.NoError(t, err)
	f.sendRaw(gw, string(payload))
}

// written are the rows of every write as "<cost key>/<source>" -> "<cost> <missing> <unavailable>".
func (f *costReportFixture) written() map[string]string {
	out := map[string]string{}
	for _, w := range f.writes {
		for _, r := range w.rows {
			out[r.CostKey.String()+"/"+r.Source] = fmt.Sprintf("%s %d %d", r.Cost, r.MissingPriceRequests, r.UsageUnavailableRequests)
		}
	}
	return out
}

func fromSource(source string, c models.ReportedCostUsage) models.ReportedCostUsage {
	c.Source = source
	return c
}

func TestCostReportService_BeforeStartTheMessageIsWrittenInline(t *testing.T) {
	f := newCostReportFixture(t)

	f.send(t, usageGatewayWSO2, juneCost(costKey1, "42.10", 1, 0), juneCost(costKey2, "0.000001", 0, 2))

	require.Len(t, f.writes, 1)
	assert.Equal(t, "ou-wso2", f.writes[0].ou, "the gateway's organization")
	assert.Equal(t, map[string]string{costKey1 + "/" + costSrc: "42.10 1 0", costKey2 + "/" + costSrc: "0.000001 0 2"}, f.written())
	for _, r := range f.writes[0].rows {
		assert.Equal(t, models.CostDimensions{
			"project": "online-shop", "agent": "returns-bot", "apiKey": "ci-key", "user": "alice@wso2.com",
			"llmProvider": "openai", "model": "gpt-4.1",
		}, r.Dimensions)
	}
}

func TestCostReportService_HeldTotalsKeepTheHigherOfEachSource(t *testing.T) {
	f := newCostReportFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })

	// A running total, a repeat, a late lower one with a higher count, then a higher one; a second
	// source of the same combination stays apart.
	for _, c := range []models.ReportedCostUsage{
		juneCost(costKey1, "10.00", 1, 0), juneCost(costKey1, "10.00", 1, 0), juneCost(costKey1, "9.00", 3, 1),
		juneCost(costKey1, "13", 0, 0), juneCost(costKey1, "12.50", 2, 0), fromSource(costSrc2, juneCost(costKey1, "4", 0, 0)),
	} {
		f.send(t, usageGatewayWSO2, c)
	}
	assert.Empty(t, f.writes, "held until the flush; no database work per message")

	f.svc.writePending(context.Background())

	require.Len(t, f.writes, 1, "one write for everything held")
	assert.Equal(t, map[string]string{costKey1 + "/" + costSrc: "13 3 1", costKey1 + "/" + costSrc2: "4 0 0"}, f.written())
}

func TestCostReportService_UnwrittenTotalsAreHeldAgainAndKeepTheHigher(t *testing.T) {
	f := newCostReportFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })
	f.send(t, usageGatewayWSO2, juneCost(costKey1, "20", 4, 0))

	f.fail = &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	f.svc.writePending(context.Background())
	f.fail = errors.New("connection reset by peer")
	f.svc.writePending(context.Background())
	require.Empty(t, f.writes)

	// A lower report arrives meanwhile; the failed write must not lose the total it held.
	f.send(t, usageGatewayWSO2, juneCost(costKey1, "15", 2, 0))
	f.fail = nil
	f.svc.writePending(context.Background())

	assert.Equal(t, map[string]string{costKey1 + "/" + costSrc: "20 4 0"}, f.written())
	f.writes = nil
	f.svc.writePending(context.Background())
	assert.Empty(t, f.writes, "nothing left held")
}

func TestCostReportService_StopWritesWhatIsHeld(t *testing.T) {
	f := newCostReportFixture(t)
	require.NoError(t, f.svc.Start(context.Background()))
	f.send(t, usageGatewayWSO2, juneCost(costKey1, "20", 0, 0))

	require.NoError(t, f.svc.Stop())

	require.Len(t, f.writes, 1)
	assert.NoError(t, f.svc.Stop(), "stopping twice is harmless")
}

func TestCostReportService_ARowTheDatabaseRejectsIsDroppedAndTheRestIsWritten(t *testing.T) {
	f := newCostReportFixture(t)
	poison := uuid.MustParse(costKey2)
	var calls int
	f.svc.repo = &repomocks.CostUsageRepositoryMock{
		RecordFunc: func(_ context.Context, ou string, rows []models.CostUsage) error {
			calls++
			for _, r := range rows {
				if r.CostKey == poison {
					return fmt.Errorf("record: %w", &pgconn.PgError{Code: "22001", Message: "value too long"})
				}
			}
			f.writes = append(f.writes, recordedCosts{ou, rows})
			return nil
		},
		DeleteBeforeFunc: func(context.Context, string, time.Time) (int64, error) { return 0, nil },
	}
	require.NoError(t, f.svc.Start(context.Background()))
	t.Cleanup(func() { _ = f.svc.Stop() })
	rows := []models.ReportedCostUsage{juneCost(costKey2, "1", 0, 0)}
	for range 5 {
		rows = append(rows, juneCost(uuid.NewString(), "1", 0, 0))
	}
	f.send(t, usageGatewayWSO2, rows...)

	f.svc.writePending(context.Background())

	assert.Len(t, f.written(), 5)
	calls = 0
	f.svc.writePending(context.Background())
	assert.Zero(t, calls, "the rejected row is not held for another flush")
}

func TestCostReportService_WholeMessageProblemsChangeNothing(t *testing.T) {
	f := newCostReportFixture(t)
	row := `{"source":"s","month":"2026-06-01","costKey":"` + costKey1 + `","llmProvider":"openai","cost":"1","missingPriceRequests":0,"usageUnavailableRequests":0}`
	rows501 := strings.TrimSuffix(strings.Repeat(row+",", 501), ",")
	for name, payload := range map[string]string{
		"not json":         `[`,
		"not an object":    `"cost"`,
		"rows is a string": `{"rows":"many"}`,
		"no rows":          `{}`,
		"501 rows":         `{"rows":[` + rows501 + `]}`,
	} {
		f.sendRaw(usageGatewayWSO2, payload)
		assert.Empty(t, f.writes, name)
	}

	// 500 rows are fine; they are one total here.
	f.sendRaw(usageGatewayWSO2, `{"rows":[`+strings.TrimSuffix(strings.Repeat(row+",", 500), ",")+`]}`)
	require.Len(t, f.writes, 1)
	assert.Len(t, f.writes[0].rows, 1)
}

func TestCostReportService_AnUnknownGatewayChangesNothing(t *testing.T) {
	f := newCostReportFixture(t)
	f.svc.HandleGatewayMessage(context.Background(), uuid.NewString(), json.RawMessage(`{"rows":[]}`))
	assert.Empty(t, f.writes)
}

func TestCostReportService_InvalidRowsAreSkipped(t *testing.T) {
	f := newCostReportFixture(t)
	noPrice := juneCost(costKey2, "0", 7, 2)
	noPrice.Project, noPrice.Agent, noPrice.APIKey, noPrice.User, noPrice.Model = "", " ", "", "", ""
	noPrice.Month = "2026-06-17" // any day of a month is that month
	noPrice.LLMProvider = "anthropic"
	older := juneCost(uuid.NewString(), "5.00", 0, 0)
	older.Month = "2026-03-01" // the kept months are April, May and June
	kept := juneCost(uuid.NewString(), "5.00", 0, 0)
	kept.Month = "2026-04-01"
	bad := func(mutate func(*models.ReportedCostUsage)) models.ReportedCostUsage {
		c := juneCost(uuid.NewString(), "1.00", 0, 0)
		mutate(&c)
		return c
	}

	f.send(t, usageGatewayWSO2,
		juneCost(costKey1, "42.10", 1, 0), noPrice, older, kept,
		bad(func(c *models.ReportedCostUsage) { c.Source = "" }),
		bad(func(c *models.ReportedCostUsage) { c.Source = strings.Repeat("a", 65) }),
		bad(func(c *models.ReportedCostUsage) { c.CostKey = "key-1" }),
		bad(func(c *models.ReportedCostUsage) { c.Month = "06/2026" }),
		bad(func(c *models.ReportedCostUsage) { c.LLMProvider = "  " }),
		bad(func(c *models.ReportedCostUsage) { c.Cost = "-1" }),
		bad(func(c *models.ReportedCostUsage) { c.MissingPriceRequests = -1 }),
		bad(func(c *models.ReportedCostUsage) { c.UsageUnavailableRequests = -1 }),
	)

	require.Len(t, f.writes, 1)
	byKey := map[string]models.CostUsage{}
	for _, r := range f.writes[0].rows {
		byKey[r.CostKey.String()] = r
	}
	require.Len(t, byKey, 3, "the valid rows inside the kept months")
	assert.Equal(t, "42.10", byKey[costKey1].Cost)
	empty := byKey[costKey2]
	assert.Equal(t, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), empty.Month)
	// Empty and blank values are dropped: the keys are absent, not empty strings.
	assert.Equal(t, models.CostDimensions{"llmProvider": "anthropic"}, empty.Dimensions)
	assert.EqualValues(t, 7, empty.MissingPriceRequests)
	assert.EqualValues(t, 2, empty.UsageUnavailableRequests)
}

func TestCostReportService_RowsOfTheWrongShapeAreSkipped(t *testing.T) {
	f := newCostReportFixture(t)
	good := `{"source":"s","month":"2026-06-01","costKey":"` + costKey1 + `","llmProvider":"openai","cost":"1.5","missingPriceRequests":0,"usageUnavailableRequests":0}`
	other := `{"source":"s","month":"2026-06-01","costKey":"` + costKey2 + `","llmProvider":"openai",`
	f.sendRaw(usageGatewayWSO2, `{"rows":[`+good+`,null,"x",7,`+
		other+`"cost":1.5},`+
		other+`"cost":"1","missingPriceRequests":1.5},`+
		other+`"cost":"1","missingPriceRequests":99999999999999999999}]}`)

	assert.Equal(t, map[string]string{costKey1 + "/s": "1.5 0 0"}, f.written())
}

func TestCostReportService_ValuesOverTheColumnLimitsAreSkipped(t *testing.T) {
	f := newCostReportFixture(t)
	long := func(n int) string { return strings.Repeat("a", n) }
	row := func(mod func(c *models.ReportedCostUsage)) models.ReportedCostUsage {
		c := juneCost(costKey2, "3.00", 0, 0)
		mod(&c)
		return c
	}
	f.send(t, usageGatewayWSO2,
		juneCost(costKey1, "5.00", 0, 0),
		row(func(c *models.ReportedCostUsage) { c.Cost = "1" + long(32) }),
		row(func(c *models.ReportedCostUsage) { c.Project = long(64) }),
		row(func(c *models.ReportedCostUsage) { c.Agent = long(64) }),
		row(func(c *models.ReportedCostUsage) { c.APIKey = long(256) }),
		row(func(c *models.ReportedCostUsage) { c.User = long(256) }),
		row(func(c *models.ReportedCostUsage) { c.Model = long(256) }),
		row(func(c *models.ReportedCostUsage) { c.LLMProvider = long(256) }),
		row(func(c *models.ReportedCostUsage) { c.Model = "gpt\x00" }),
	)
	assert.Equal(t, map[string]string{costKey1 + "/" + costSrc: "5.00 0 0"}, f.written())

	// The limits themselves are valid.
	f.writes = nil
	f.send(t, usageGatewayWSO2, row(func(c *models.ReportedCostUsage) {
		c.Project, c.Agent, c.APIKey, c.User, c.Model, c.LLMProvider = long(63), long(63), long(255), long(255), long(255), long(255)
		c.Source = long(64)
	}))
	assert.Len(t, f.written(), 1)
}

func TestCostReportService_NonCanonicalAmountsSkipTheRow(t *testing.T) {
	f := newCostReportFixture(t)
	rows := []models.ReportedCostUsage{juneCost(costKey1, "42.10", 0, 0)}
	for _, v := range []string{"+5", "1/3", "0x10", "1e100", " 5", "5.", ".5", "-1", "00.5", ""} {
		rows = append(rows, juneCost(uuid.NewString(), v, 0, 0))
	}
	f.send(t, usageGatewayWSO2, rows...)

	assert.Equal(t, map[string]string{costKey1 + "/" + costSrc: "42.10 0 0"}, f.written())
}

func TestCostReportService_OrganizationIsTheGatewaysAndLookedUpOnce(t *testing.T) {
	f := newCostReportFixture(t)
	f.send(t, usageGatewayWSO2, juneCost(costKey1, "42.10", 0, 0))
	f.send(t, usageGatewayAcme, juneCost(costKey1, "7.00", 0, 0))
	f.send(t, usageGatewayWSO2, juneCost(costKey1, "43.10", 0, 0))

	require.Len(t, f.writes, 3)
	assert.Equal(t, "ou-wso2", f.writes[0].ou)
	assert.Equal(t, "ou-acme", f.writes[1].ou, "the same source in another organization is that organization's")
	assert.Equal(t, "ou-acme", f.writes[1].rows[0].OUID)
	assert.Equal(t, 2, f.gatewayQ, "one lookup per gateway")
}

func TestCostReportService_RetentionDeletesOlderMonthsOncePerMonth(t *testing.T) {
	f := newCostReportFixture(t)
	send := func(gw *models.Gateway) { f.send(t, gw, juneCost(costKey1, "1.00", 0, 0)) }

	send(usageGatewayWSO2)
	send(usageGatewayWSO2)
	send(usageGatewayAcme)
	sort.Strings(f.cut)
	assert.Equal(t, []string{"ou-acme@2026-04-01", "ou-wso2@2026-04-01"}, f.cut, "months before current-2, once per organization")

	f.now = time.Date(2026, time.July, 1, 0, 5, 0, 0, time.UTC)
	send(usageGatewayWSO2)
	assert.Equal(t, "ou-wso2@2026-05-01", f.cut[len(f.cut)-1], "the first write of the next month")
	assert.Len(t, f.cut, 3)
}

func TestCostRow_PacksTheReportedFieldsIntoDimensions(t *testing.T) {
	c := juneCost(costKey1, "1.00", 0, 0)
	c.Project, c.Model = "  ", ""
	row, err := costRow("ou-wso2", c)
	require.NoError(t, err)
	assert.Equal(t, models.CostDimensions{
		"agent": "returns-bot", "apiKey": "ci-key", "user": "alice@wso2.com", "llmProvider": "openai",
	}, row.Dimensions)
	_, hasSource := row.Dimensions["source"]
	assert.False(t, hasSource, "the source is a column, not a dimension")
	assert.Equal(t, costSrc, row.Source)
}

// checkCostDimensions guards the shape of the stored object: known keys only, at most 16.
func TestCheckCostDimensions(t *testing.T) {
	c := juneCost(costKey1, "1.00", 0, 0)
	assert.NoError(t, checkCostDimensions(models.CostDimensions{"llmProvider": "openai"}, c))
	assert.ErrorContains(t, checkCostDimensions(models.CostDimensions{"llmProvider": "openai", "region": "eu"}, c), "not known")
	many := models.CostDimensions{}
	for i := range maxCostDimensions + 1 {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	assert.ErrorContains(t, checkCostDimensions(many, c), "at most 16")
	c.LLMProvider = ""
	assert.ErrorContains(t, checkCostDimensions(models.CostDimensions{}, c), "llmProvider is empty")
}

func TestCheckCostSource(t *testing.T) {
	for _, ok := range []string{costSrc, "gw-a", "a b", strings.Repeat("x", 64), strings.Repeat("é", 64)} {
		assert.NoError(t, checkCostSource(ok), ok)
	}
	for name, bad := range map[string]string{
		"empty": "", "65": strings.Repeat("x", 65), "NUL": "a\x00b", "newline": "a\nb", "invalid UTF-8": "a\xffb",
	} {
		assert.Error(t, checkCostSource(bad), name)
	}
}

// An environment is a dimension like the others: stored when reported, absent when not.
func TestCostRow_StoresTheEnvironment(t *testing.T) {
	c := juneCost(costKey1, "1.00", 0, 0)
	c.Environment = "  production "
	row, err := costRow("ou-wso2", c)
	require.NoError(t, err)
	assert.Equal(t, "production", row.Dimensions[models.CostDimEnvironment])

	row, err = costRow("ou-wso2", juneCost(costKey1, "1.00", 0, 0))
	require.NoError(t, err)
	_, has := row.Dimensions[models.CostDimEnvironment]
	assert.False(t, has, "a row without an environment has no key")

	c.Environment = strings.Repeat("e", maxProjectLen+1)
	_, err = costRow("ou-wso2", c)
	assert.ErrorContains(t, err, "environment")
}
