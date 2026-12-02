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
	"math"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// costBatchTimeout bounds the work on one cost batch; past it the batch gets no acknowledgement and
// the gateway sends it again.
const costBatchTimeout = 30 * time.Second

// CostReportService applies the cost batches gateways send (cost.report) exactly once and
// acknowledges them (cost.ack). A batch holds the cost INCREMENTS since the previous acknowledged
// batch of its source (a gateway controller process) and is numbered: the control plane remembers
// the last number it added per (organization, source), so a batch delivered twice, concurrently or
// after a retry is added once. The numbers are kept in this process's memory only: a batch added
// just before a restart, or by another replica, and then sent again is added again. The
// acknowledgement is sent only after the commit, on the connection that sent the batch. A failure
// the gateway can survive (the database is unreachable, the process is stopping) sends no
// acknowledgement: the gateway sends the same batch again. The path is synchronous per batch; a
// gateway has one batch in flight per source.
type CostReportService interface {
	GatewayMessageHandler
}

type costReportService struct {
	repo repositories.CostUsageRepository
	orgs gatewayOrgs
	now  func() time.Time

	// keptFrom is the first kept month per organization already purged by this process: the first
	// batch of a new month deletes what no longer counts, not a schedule.
	retentionMu sync.Mutex
	keptFrom    map[string]time.Time

	// senders remembers the last batch added of each gateway controller process.
	sendersMu sync.Mutex
	senders   map[costSenderKey]*costSender

	// skipLog limits the log lines about rows that are skipped: a gateway that keeps sending the
	// same bad row must not fill the log.
	skipLog logLimiter
}

// NewCostReportService creates a CostReportService.
func NewCostReportService(repo repositories.CostUsageRepository, gatewayRepo repositories.GatewayRepository) CostReportService {
	return &costReportService{
		repo: repo, orgs: gatewayOrgs{repo: gatewayRepo}, now: time.Now, keptFrom: map[string]time.Time{},
		senders: map[costSenderKey]*costSender{},
	}
}

func (s *costReportService) logSkipped(log *slog.Logger, msg string, args ...any) {
	if ok, held := s.skipLog.allow(s.now()); ok {
		log.Warn(msg, append(args, "similarSuppressed", held)...)
	}
}

// HandleGatewayMessage applies a cost.report payload and answers with a cost.ack through reply.
func (s *costReportService) HandleGatewayMessage(ctx context.Context, gatewayID string, payload json.RawMessage, reply GatewayReply) {
	log := slog.With("gatewayID", utils.SanitizeForLog(gatewayID))
	ctx, cancel := context.WithTimeout(ctx, costBatchTimeout)
	defer cancel()
	ack, send := s.apply(ctx, gatewayID, payload, log)
	if !send || reply == nil {
		return
	}
	// The batch is committed (or rejected): a failed reply changes nothing, the gateway sends the
	// batch again and is told duplicate.
	if err := reply(models.GatewayOutboundMessage{Type: models.GatewayMessageCostAck, Payload: ack}); err != nil {
		log.Warn("Failed to send a cost acknowledgement", "source", keyForLog(ack.Source), "seq", ack.Seq,
			"status", ack.Status, "error", utils.SanitizeForLog(err.Error()))
	}
}

// apply validates and applies a batch. The bool is false when no acknowledgement may be sent.
func (s *costReportService) apply(ctx context.Context, gatewayID string, payload json.RawMessage, log *slog.Logger) (models.CostAck, bool) {
	var msg models.CostReportMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		// A type error still fills the fields that parsed, so the gateway can tell which batch it was.
		return s.rejected(log, msg, "the payload is not a cost report"), true
	}
	if err := checkCostSource(msg.Source); err != nil {
		msg.Source = ""
		return s.rejected(log, msg, err.Error()), true
	}
	switch {
	case msg.Seq == 0:
		return s.rejected(log, msg, "seq is missing"), true
	case msg.Seq > math.MaxInt64:
		return s.rejected(log, msg, "seq is too large"), true
	case len(msg.Rows) > models.MaxCostReportRows:
		return s.rejected(log, msg, fmt.Sprintf("the batch has %d rows, at most %d", len(msg.Rows), models.MaxCostReportRows)), true
	}
	// The organization is the gateway's, never what the message says. A gateway that cannot be read
	// is a failure to retry, not a bad batch.
	ouID, ok := s.orgs.of(gatewayID, log)
	if !ok {
		return models.CostAck{}, false
	}
	rows, skipped := s.validate(ouID, msg.Rows, log)
	log = log.With("source", msg.Source, "seq", msg.Seq)
	applied, err := s.addOnce(ctx, ouID, msg.Source, msg.Seq, rows)
	if err != nil {
		if isDataError(err) {
			// The database refuses this batch's data (for example a sum that no longer fits its
			// column); a retry would fail the same way, so the gateway is told to drop it.
			log.Error("Cost batch rejected by the database", "error", utils.SanitizeForLog(err.Error()))
			return models.CostAck{
				Source: msg.Source, Seq: msg.Seq, Status: models.CostAckRejected,
				Reason: "the database rejected the batch",
			}, true
		}
		log.Error("Failed to apply a cost batch; it will be sent again", "error", utils.SanitizeForLog(err.Error()))
		return models.CostAck{}, false
	}
	s.dropOldMonths(ctx, ouID, costFirstMonth(s.now()), log)
	if !applied {
		log.Debug("Duplicate cost batch ignored")
		return models.CostAck{Source: msg.Source, Seq: msg.Seq, Status: models.CostAckDuplicate}, true
	}
	log.Debug("Cost batch applied", "rows", len(rows), "skipped", skipped)
	return models.CostAck{Source: msg.Source, Seq: msg.Seq, Status: models.CostAckApplied, Applied: len(rows), Skipped: skipped}, true
}

// costSenderRetention is how long a sender is remembered without a batch. A sender has one batch in
// flight, so its next batch shows the last one's acknowledgement arrived; the number of a sender that
// never sends again (a restarted gateway controller) is forgotten after this.
const costSenderRetention = 60 * 24 * time.Hour

type costSenderKey struct{ ouID, source string }

// costSender is the last cost batch added of one gateway controller process.
type costSender struct {
	mu      sync.Mutex // one batch of a sender is added at a time
	lastSeq uint64     // guarded by mu
	seenAt  time.Time  // guarded by costReportService.sendersMu
}

// addOnce adds a batch's rows unless its sender's batch of this or a later number was added already
// (false). A gap in the numbers is accepted. A batch that fails is not remembered.
func (s *costReportService) addOnce(ctx context.Context, ouID, source string, seq uint64, rows []models.CostUsage) (bool, error) {
	sender := s.sender(costSenderKey{ouID, source})
	// A second delivery that arrives while the first is being added waits for it.
	sender.mu.Lock()
	defer sender.mu.Unlock()
	if seq <= sender.lastSeq {
		return false, nil
	}
	if err := s.repo.Add(ctx, ouID, rows); err != nil {
		return false, err
	}
	sender.lastSeq = seq
	return true, nil
}

// sender returns what is remembered of a sender. A new sender is when the idle ones are forgotten.
func (s *costReportService) sender(key costSenderKey) *costSender {
	s.sendersMu.Lock()
	defer s.sendersMu.Unlock()
	now := s.now()
	sender := s.senders[key]
	if sender == nil {
		for k, old := range s.senders {
			if now.Sub(old.seenAt) > costSenderRetention {
				delete(s.senders, k)
			}
		}
		sender = &costSender{}
		s.senders[key] = sender
	}
	sender.seenAt = now
	return sender
}

// rejected builds the acknowledgement of a batch that is dropped as a whole.
func (s *costReportService) rejected(log *slog.Logger, msg models.CostReportMessage, reason string) models.CostAck {
	s.logSkipped(log, "Cost batch rejected", "reason", reason)
	return models.CostAck{Source: msg.Source, Seq: msg.Seq, Status: models.CostAckRejected, Reason: reason}
}

// validate keeps the rows of a batch that are valid; the others are skipped, counted and logged, and
// the rest is still applied.
func (s *costReportService) validate(ouID string, raw []json.RawMessage, log *slog.Logger) ([]models.CostUsage, int) {
	first := costFirstMonth(s.now())
	rows := make([]models.CostUsage, 0, len(raw))
	skipped := 0
	for _, r := range raw {
		var c models.ReportedCostUsage
		if err := json.Unmarshal(r, &c); err != nil {
			s.logSkipped(log, "Invalid cost usage ignored", "reason", "the row is not a cost row")
			skipped++
			continue
		}
		row, err := costRow(ouID, c)
		if err != nil {
			s.logSkipped(log, "Invalid cost usage ignored", "costKey", keyForLog(c.CostKey), "reason", err.Error())
			skipped++
			continue
		}
		if row.Month.Before(first) {
			skipped++ // older than the kept months
			continue
		}
		rows = append(rows, row)
	}
	return rows, skipped
}

// checkCostSource validates the source of a cost batch: 1 to 64 printable characters, no NUL.
func checkCostSource(source string) error {
	switch {
	case source == "":
		return errors.New("source is missing")
	case utf8.RuneCountInString(source) > models.MaxCostSourceLen:
		return fmt.Errorf("source is longer than %d characters", models.MaxCostSourceLen)
	case utils.HasUnstorableText(source):
		return errors.New("source has a NUL or invalid UTF-8")
	}
	for _, r := range source {
		if !unicode.IsPrint(r) {
			return errors.New("source has a character that is not printable")
		}
	}
	return nil
}

// costRow validates one reported cost increment.
func costRow(ouID string, c models.ReportedCostUsage) (models.CostUsage, error) {
	month, err := time.Parse(time.DateOnly, c.Month)
	if err != nil {
		return models.CostUsage{}, errors.New("month: not a date")
	}
	key, err := uuid.Parse(c.CostKey)
	if err != nil {
		return models.CostUsage{}, errors.New("costKey: not a UUID")
	}
	dims := models.CostDimensions{}
	for _, f := range []struct{ name, value string }{
		{models.CostDimLLMProvider, c.LLMProvider},
		{models.CostDimProject, c.Project},
		{models.CostDimAgent, c.Agent},
		{models.CostDimAPIKey, c.APIKey},
		{models.CostDimEnvironment, c.Environment},
		{models.CostDimUser, c.User},
		{models.CostDimModel, c.Model},
	} {
		// An unknown value has no key. llmProvider is stored as reported (it is never blank, which
		// checkCostDimensions enforces); the others trimmed.
		if v := strings.TrimSpace(f.value); v != "" {
			if f.name == models.CostDimLLMProvider {
				v = f.value
			}
			dims[f.name] = v
		}
	}
	if err := checkCostDimensions(dims, c); err != nil {
		return models.CostUsage{}, err
	}
	if err := checkAmount(c.Cost, min(c.MissingPriceRequests, c.UsageUnavailableRequests)); err != nil {
		return models.CostUsage{}, fmt.Errorf("cost: %w", err)
	}
	return models.CostUsage{
		OUID: ouID, Month: monthOf(month), CostKey: key,
		Dimensions: dims, Cost: c.Cost,
		MissingPriceRequests: c.MissingPriceRequests, UsageUnavailableRequests: c.UsageUnavailableRequests,
	}, nil
}

// maxCostDimensions is how many keys the dimensions of a cost row may have.
const maxCostDimensions = 16

// costDimensionMaxLen is the dimensions a cost row may have, with the longest value of each (the
// widths the dimensions had as columns). A future dimension is added by extending this set (and
// the groupBy and filter whitelist in cost_service.go, the REST enum and the console list); the
// table needs no migration.
var costDimensionMaxLen = map[string]int{
	models.CostDimProject:     maxProjectLen,
	models.CostDimAgent:       maxProjectLen,
	models.CostDimAPIKey:      maxTextLen,
	models.CostDimEnvironment: maxProjectLen,
	models.CostDimUser:        maxTextLen,
	models.CostDimLLMProvider: maxTextLen,
	models.CostDimModel:       maxTextLen,
}

// checkCostDimensions checks the dimensions of a cost row: only known keys, at most
// maxCostDimensions of them, llmProvider present, and every value within its limit, with no NUL
// or invalid UTF-8. The raw reported values are checked, not the trimmed ones, as before.
func checkCostDimensions(dims models.CostDimensions, c models.ReportedCostUsage) error {
	raw := map[string]string{
		models.CostDimLLMProvider: c.LLMProvider, models.CostDimProject: c.Project, models.CostDimAgent: c.Agent,
		models.CostDimAPIKey: c.APIKey, models.CostDimEnvironment: c.Environment,
		models.CostDimUser: c.User, models.CostDimModel: c.Model,
	}
	if len(dims) > maxCostDimensions {
		return fmt.Errorf("dimensions has %d keys, at most %d", len(dims), maxCostDimensions)
	}
	for _, name := range []string{
		models.CostDimLLMProvider, models.CostDimProject, models.CostDimAgent,
		models.CostDimAPIKey, models.CostDimEnvironment, models.CostDimUser, models.CostDimModel,
	} {
		if err := checkText(name, raw[name], costDimensionMaxLen[name], name == models.CostDimLLMProvider); err != nil {
			return err
		}
	}
	for k := range dims {
		if _, known := costDimensionMaxLen[k]; !known {
			return fmt.Errorf("dimension %q is not known", utils.SanitizeForLog(k))
		}
	}
	return nil
}

// monthOf is the first of t's UTC month.
func monthOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// costFirstMonth is the oldest kept month.
func costFirstMonth(now time.Time) time.Time {
	return monthOf(now).AddDate(0, -(costMonthsKept - 1), 0)
}

// dropOldMonths deletes the organization's months before first (and its idle cursors), once per new
// first month on this process: when a month starts, the oldest kept one goes. A failure is tried
// again with the next batch.
func (s *costReportService) dropOldMonths(ctx context.Context, ouID string, first time.Time, log *slog.Logger) {
	s.retentionMu.Lock()
	done := s.keptFrom[ouID].Equal(first)
	s.retentionMu.Unlock()
	if done {
		return
	}
	deleted, err := s.repo.DeleteBefore(ctx, ouID, first)
	if err != nil {
		log.Error("Failed to delete cost usage older than the kept months", "error", err)
		return
	}
	s.retentionMu.Lock()
	s.keptFrom[ouID] = first
	s.retentionMu.Unlock()
	if deleted > 0 {
		log.Info("Deleted cost usage older than the kept months", "rows", deleted)
	}
}
