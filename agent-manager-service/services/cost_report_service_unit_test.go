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
)

func juneCost(key, cost string, missing, unavailable int64) models.ReportedCostUsage {
	return models.ReportedCostUsage{
		Month: "2026-06-01", CostKey: key, Project: "online-shop", Agent: "returns-bot", APIKey: "ci-key", User: "alice@wso2.com",
		LLMProvider: "openai", Model: "gpt-4.1", Cost: cost, MissingPriceRequests: missing, UsageUnavailableRequests: unavailable,
	}
}

type appliedBatch struct {
	ou   string
	rows []models.CostUsage
}

// costReportFixture is a cost report service over a mocked repository that keeps a log of calls, in order
// with the replies, and can fail.
type costReportFixture struct {
	svc *costReportService
	now time.Time

	events  []string // "apply" and "reply:<status>" in order
	batches []appliedBatch
	acks    []models.CostAck
	cut     []string // "<ou>@<month>" per DeleteBefore

	applyErr error
	replyErr error
	gatewayQ int
}

func newCostReportFixture(t *testing.T) *costReportFixture {
	t.Helper()
	f := &costReportFixture{now: time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)}
	repo := &repomocks.CostUsageRepositoryMock{
		AddFunc: func(_ context.Context, ou string, rows []models.CostUsage) error {
			f.events = append(f.events, "apply")
			if f.applyErr != nil {
				return f.applyErr
			}
			f.batches = append(f.batches, appliedBatch{ou, rows})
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
	f.svc = NewCostReportService(repo, gateways).(*costReportService)
	f.svc.now = func() time.Time { return f.now }
	return f
}

func (f *costReportFixture) reply(msg any) error {
	out, ok := msg.(models.GatewayOutboundMessage)
	if !ok || out.Type != models.GatewayMessageCostAck {
		return fmt.Errorf("unexpected reply %T", msg)
	}
	ack := out.Payload.(models.CostAck)
	f.events = append(f.events, "reply:"+ack.Status)
	f.acks = append(f.acks, ack)
	return f.replyErr
}

func (f *costReportFixture) sendRaw(gw *models.Gateway, payload string) {
	f.svc.HandleGatewayMessage(context.Background(), gw.UUID.String(), json.RawMessage(payload), f.reply)
}

func (f *costReportFixture) send(t *testing.T, gw *models.Gateway, source string, seq uint64, rows ...models.ReportedCostUsage) {
	t.Helper()
	raw := make([]json.RawMessage, len(rows))
	for i, r := range rows {
		b, err := json.Marshal(r)
		require.NoError(t, err)
		raw[i] = b
	}
	payload, err := json.Marshal(models.CostReportMessage{Source: source, Seq: seq, Rows: raw})
	require.NoError(t, err)
	f.sendRaw(gw, string(payload))
}

func (f *costReportFixture) onlyAck(t *testing.T) models.CostAck {
	t.Helper()
	require.Len(t, f.acks, 1)
	return f.acks[0]
}

func TestCostReportService_AppliedBatchIsAcknowledgedAfterTheCommit(t *testing.T) {
	f := newCostReportFixture(t)

	f.send(t, usageGatewayWSO2, costSrc, 7, juneCost(costKey1, "42.10", 1, 0), juneCost(costKey2, "0.000001", 0, 2))

	assert.Equal(t, []string{"apply", "reply:applied"}, f.events, "the ack follows the commit")
	assert.Equal(t, models.CostAck{Source: costSrc, Seq: 7, Status: "applied", Applied: 2}, f.onlyAck(t))
	require.Len(t, f.batches, 1)
	b := f.batches[0]
	assert.Equal(t, "ou-wso2", b.ou, "the gateway's organization")
	require.Len(t, b.rows, 2)
	assert.Equal(t, "42.10", b.rows[0].Cost)
	assert.Equal(t, models.CostDimensions{
		"project": "online-shop", "agent": "returns-bot", "apiKey": "ci-key", "user": "alice@wso2.com",
		"llmProvider": "openai", "model": "gpt-4.1",
	}, b.rows[0].Dimensions)
}

func TestCostReportService_AckJSONShape(t *testing.T) {
	b, err := json.Marshal(models.GatewayOutboundMessage{
		Type:    models.GatewayMessageCostAck,
		Payload: models.CostAck{Source: "s", Seq: 3, Status: "rejected", Reason: "seq is missing"},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"cost.ack","payload":{"source":"s","seq":3,"status":"rejected","applied":0,"skipped":0,"reason":"seq is missing"}}`, string(b))
	b, err = json.Marshal(models.GatewayOutboundMessage{
		Type:    models.GatewayMessageCostAck,
		Payload: models.CostAck{Source: "s", Seq: 3, Status: "duplicate"},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"cost.ack","payload":{"source":"s","seq":3,"status":"duplicate","applied":0,"skipped":0}}`, string(b))
}

func TestCostReportService_ARepeatedOrOlderBatchIsADuplicate(t *testing.T) {
	f := newCostReportFixture(t)
	for _, step := range []struct {
		seq  uint64
		want string
	}{{4, "applied"}, {4, "duplicate"}, {3, "duplicate"}, {9, "applied"}, {5, "duplicate"}, {10, "applied"}} {
		f.acks = nil
		f.send(t, usageGatewayWSO2, costSrc, step.seq, juneCost(costKey1, "1", 0, 0))
		assert.Equal(t, step.want, f.onlyAck(t).Status, "seq %d", step.seq)
	}
	assert.Len(t, f.batches, 3, "only seq 4, 9 and 10 reach the database; a gap is accepted")

	f.acks = nil
	f.send(t, usageGatewayWSO2, "another-source", 1, juneCost(costKey1, "1", 0, 0))
	assert.Equal(t, models.CostAck{Source: "another-source", Seq: 1, Status: "applied", Applied: 1}, f.onlyAck(t))
}

func TestCostReportService_AnIdleSenderIsForgotten(t *testing.T) {
	f := newCostReportFixture(t)
	send := func(source string, seq uint64) string {
		f.acks = nil
		f.send(t, usageGatewayWSO2, source, seq, juneCost(costKey1, "1", 0, 0))
		return f.onlyAck(t).Status
	}
	send("idle", 1)
	send("active", 1)

	f.now = f.now.Add(costSenderRetention - time.Hour)
	assert.Equal(t, "duplicate", send("active", 1))
	f.now = f.now.Add(2 * time.Hour)
	send("new", 1) // a new sender: the idle ones are forgotten

	assert.Len(t, f.svc.senders, 2)
	assert.Equal(t, "duplicate", send("active", 1), "a sender heard from lately stays")
}

func TestCostReportService_NoAckWhenTheCommitFails(t *testing.T) {
	f := newCostReportFixture(t)
	f.applyErr = &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}

	f.send(t, usageGatewayWSO2, costSrc, 4, juneCost(costKey1, "1", 0, 0))
	f.applyErr = errors.New("connection reset by peer")
	f.send(t, usageGatewayWSO2, costSrc, 4, juneCost(costKey1, "1", 0, 0))

	assert.Empty(t, f.acks, "the gateway sends the same batch again")
	assert.Equal(t, []string{"apply", "apply"}, f.events)

	// The retry after the database is back is acknowledged.
	f.applyErr = nil
	f.send(t, usageGatewayWSO2, costSrc, 4, juneCost(costKey1, "1", 0, 0))
	assert.Equal(t, "applied", f.onlyAck(t).Status)
}

func TestCostReportService_ADataErrorOfTheDatabaseRejectsTheBatch(t *testing.T) {
	f := newCostReportFixture(t)
	f.applyErr = fmt.Errorf("add: %w", &pgconn.PgError{Code: "22001", Message: "value too long"})

	f.send(t, usageGatewayWSO2, costSrc, 4, juneCost(costKey1, "1", 0, 0))

	ack := f.onlyAck(t)
	assert.Equal(t, "rejected", ack.Status)
	assert.Equal(t, uint64(4), ack.Seq)
	assert.NotEmpty(t, ack.Reason)
}

func TestCostReportService_AFailedReplyIsOnlyLogged(t *testing.T) {
	f := newCostReportFixture(t)
	f.replyErr = errors.New("connection is closed")

	f.send(t, usageGatewayWSO2, costSrc, 1, juneCost(costKey1, "1", 0, 0))
	assert.Len(t, f.batches, 1, "the batch is committed")

	// No reply function at all (no connection): nothing panics.
	f.svc.HandleGatewayMessage(context.Background(), usageGatewayWSO2.UUID.String(),
		json.RawMessage(`{"source":"s","seq":2,"rows":[]}`), nil)
	assert.Len(t, f.batches, 2)
}

func TestCostReportService_WholeBatchProblemsAreRejectedWithoutChanges(t *testing.T) {
	f := newCostReportFixture(t)
	row := `{"month":"2026-06-01","costKey":"` + costKey1 + `","llmProvider":"openai","cost":"1","missingPriceRequests":0,"usageUnavailableRequests":0}`
	rows501 := strings.TrimSuffix(strings.Repeat(row+",", 501), ",")
	for name, payload := range map[string]string{
		"not json":          `[`,
		"not an object":     `"cost"`,
		"rows is a string":  `{"source":"s","seq":1,"rows":"many"}`,
		"missing source":    `{"seq":1,"rows":[` + row + `]}`,
		"blank source":      `{"source":"","seq":1,"rows":[` + row + `]}`,
		"long source":       `{"source":"` + strings.Repeat("a", 65) + `","seq":1,"rows":[` + row + `]}`,
		"unprintable":       `{"source":"a\u0000b","seq":1,"rows":[` + row + `]}`,
		"missing seq":       `{"source":"s","rows":[` + row + `]}`,
		"zero seq":          `{"source":"s","seq":0,"rows":[` + row + `]}`,
		"negative seq":      `{"source":"s","seq":-1,"rows":[` + row + `]}`,
		"fractional seq":    `{"source":"s","seq":1.5,"rows":[` + row + `]}`,
		"seq beyond BIGINT": `{"source":"s","seq":18446744073709551615,"rows":[` + row + `]}`,
		"501 rows":          `{"source":"s","seq":1,"rows":[` + rows501 + `]}`,
	} {
		f.acks, f.batches = nil, nil
		f.sendRaw(usageGatewayWSO2, payload)
		ack := f.onlyAck(t)
		assert.Equal(t, "rejected", ack.Status, name)
		assert.NotEmpty(t, ack.Reason, name)
		assert.Empty(t, f.batches, name)
		assert.Zero(t, ack.Applied, name)
	}

	// 500 rows are fine.
	f.acks, f.batches = nil, nil
	f.sendRaw(usageGatewayWSO2, `{"source":"s","seq":1,"rows":[`+strings.TrimSuffix(strings.Repeat(row+",", 500), ",")+`]}`)
	assert.Equal(t, models.CostAck{Source: "s", Seq: 1, Status: "applied", Applied: 500}, f.onlyAck(t))
}

func TestCostReportService_ARejectedAckNamesWhatParsed(t *testing.T) {
	f := newCostReportFixture(t)
	f.sendRaw(usageGatewayWSO2, `{"source":"s","seq":5,"rows":"many"}`)
	ack := f.onlyAck(t)
	assert.Equal(t, "s", ack.Source)
	assert.EqualValues(t, 5, ack.Seq)
}

func TestCostReportService_AnUnknownGatewayGetsNoAckAndChangesNothing(t *testing.T) {
	f := newCostReportFixture(t)
	f.svc.HandleGatewayMessage(context.Background(), uuid.NewString(),
		json.RawMessage(`{"source":"s","seq":1,"rows":[]}`), f.reply)
	assert.Empty(t, f.acks)
	assert.Empty(t, f.batches)
}

func TestCostReportService_InvalidRowsAreSkippedAndCounted(t *testing.T) {
	f := newCostReportFixture(t)
	noPrice := juneCost(costKey2, "0.00", 7, 2)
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

	f.send(t, usageGatewayWSO2, costSrc, 1,
		juneCost(costKey1, "42.10", 1, 0), noPrice, older, kept,
		bad(func(c *models.ReportedCostUsage) { c.CostKey = "key-1" }),
		bad(func(c *models.ReportedCostUsage) { c.Month = "06/2026" }),
		bad(func(c *models.ReportedCostUsage) { c.LLMProvider = "  " }),
		bad(func(c *models.ReportedCostUsage) { c.Cost = "-1" }),
		bad(func(c *models.ReportedCostUsage) { c.MissingPriceRequests = -1 }),
		bad(func(c *models.ReportedCostUsage) { c.UsageUnavailableRequests = -1 }),
	)

	assert.Equal(t, models.CostAck{Source: costSrc, Seq: 1, Status: "applied", Applied: 3, Skipped: 7}, f.onlyAck(t))
	byKey := map[string]models.CostUsage{}
	for _, r := range f.batches[0].rows {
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
	good := `{"month":"2026-06-01","costKey":"` + costKey1 + `","llmProvider":"openai","cost":"1.5","missingPriceRequests":0,"usageUnavailableRequests":0}`
	f.sendRaw(usageGatewayWSO2, `{"source":"s","seq":1,"rows":[`+good+`,null,"x",7,`+
		`{"month":"2026-06-01","costKey":"`+costKey2+`","llmProvider":"openai","cost":1.5},`+
		`{"month":"2026-06-01","costKey":"`+costKey2+`","llmProvider":"openai","cost":"1","missingPriceRequests":1.5},`+
		`{"month":"2026-06-01","costKey":"`+costKey2+`","llmProvider":"openai","cost":"1","missingPriceRequests":99999999999999999999}]}`)

	assert.Equal(t, models.CostAck{Source: "s", Seq: 1, Status: "applied", Applied: 1, Skipped: 6}, f.onlyAck(t))
}

func TestCostReportService_ValuesOverTheColumnLimitsAreSkipped(t *testing.T) {
	f := newCostReportFixture(t)
	long := func(n int) string { return strings.Repeat("a", n) }
	row := func(mod func(c *models.ReportedCostUsage)) models.ReportedCostUsage {
		c := juneCost(costKey2, "3.00", 0, 0)
		mod(&c)
		return c
	}
	f.send(t, usageGatewayWSO2, costSrc, 1,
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
	assert.Equal(t, models.CostAck{Source: costSrc, Seq: 1, Status: "applied", Applied: 1, Skipped: 8}, f.onlyAck(t))

	// The limits themselves are valid.
	f.acks = nil
	f.send(t, usageGatewayWSO2, costSrc, 2, row(func(c *models.ReportedCostUsage) {
		c.Project, c.Agent, c.APIKey, c.User, c.Model, c.LLMProvider = long(63), long(63), long(255), long(255), long(255), long(255)
	}))
	assert.Equal(t, "applied", f.onlyAck(t).Status)
	assert.Equal(t, 1, f.acks[0].Applied)
}

func TestCostReportService_NonCanonicalAmountsSkipTheRow(t *testing.T) {
	f := newCostReportFixture(t)
	rows := []models.ReportedCostUsage{juneCost(costKey1, "42.10", 0, 0)}
	for _, v := range []string{"+5", "1/3", "0x10", "1e100", " 5", "5.", ".5", "-1", "00.5", ""} {
		rows = append(rows, juneCost(uuid.NewString(), v, 0, 0))
	}
	f.send(t, usageGatewayWSO2, costSrc, 1, rows...)

	assert.Equal(t, models.CostAck{Source: costSrc, Seq: 1, Status: "applied", Applied: 1, Skipped: 10}, f.onlyAck(t))
	require.Len(t, f.batches[0].rows, 1)
	assert.Equal(t, "42.10", f.batches[0].rows[0].Cost)
}

func TestCostReportService_OrganizationIsTheGatewaysAndLookedUpOnce(t *testing.T) {
	f := newCostReportFixture(t)
	f.send(t, usageGatewayWSO2, costSrc, 1, juneCost(costKey1, "42.10", 0, 0))
	f.send(t, usageGatewayAcme, costSrc, 1, juneCost(costKey1, "7.00", 0, 0))
	f.send(t, usageGatewayWSO2, costSrc, 2, juneCost(costKey1, "1.00", 0, 0))

	require.Len(t, f.batches, 3)
	assert.Equal(t, "ou-wso2", f.batches[0].ou)
	assert.Equal(t, "ou-acme", f.batches[1].ou, "the same source in another organization is that organization's")
	assert.Equal(t, "ou-acme", f.batches[1].rows[0].OUID)
	assert.Equal(t, 2, f.gatewayQ, "one lookup per gateway")
}

func TestCostReportService_RetentionDeletesOlderMonthsOncePerMonth(t *testing.T) {
	f := newCostReportFixture(t)
	send := func(gw *models.Gateway, seq uint64) {
		f.send(t, gw, costSrc, seq, juneCost(costKey1, "1.00", 0, 0))
	}

	send(usageGatewayWSO2, 1)
	send(usageGatewayWSO2, 2)
	send(usageGatewayAcme, 1)
	sort.Strings(f.cut)
	assert.Equal(t, []string{"ou-acme@2026-04-01", "ou-wso2@2026-04-01"}, f.cut, "months before current-2, once per organization")

	f.now = time.Date(2026, time.July, 1, 0, 5, 0, 0, time.UTC)
	send(usageGatewayWSO2, 3)
	assert.Equal(t, "ou-wso2@2026-05-01", f.cut[len(f.cut)-1], "the first batch of the next month")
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
	assert.False(t, hasSource)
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
