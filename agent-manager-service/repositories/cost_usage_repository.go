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
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// CostCursorRetention is how long a cost report cursor is kept without a batch: the purge of old
// months also deletes the cursors idle for this long.
const CostCursorRetention = 60 * 24 * time.Hour

// CostUsageRepository keeps what LLM traffic cost per organization, month and combination of
// values.
//
//go:generate moq -rm -fmt goimports -skip-ensure -pkg repomocks -out repomocks/cost_usage_repository_mock.go . CostUsageRepository:CostUsageRepositoryMock
type CostUsageRepository interface {
	// ApplyBatch applies one cost batch of a sender exactly once, in one transaction: it locks the
	// sender's cursor (organization, source); a seq not above the cursor's last_seq is a duplicate
	// and changes nothing (false); otherwise it ADDS each row's increments to the row of its
	// (organization, month, cost key), exactly (decimal addition in the database), sets last_seq to
	// seq and commits (true). Rows of the batch with the same key are summed first. A gap in seq is
	// accepted. Any error leaves cursor and rows unchanged, so the same batch can be sent again.
	ApplyBatch(ctx context.Context, ouID, source string, seq int64, rows []models.CostUsage) (bool, error)
	// Since returns the organization's rows of the months starting at or after from.
	Since(ctx context.Context, ouID string, from time.Time) ([]models.CostUsage, error)
	// DeleteBefore deletes the organization's rows of months before before, and its cursors not
	// updated for CostCursorRetention. It returns how many rows went.
	DeleteBefore(ctx context.Context, ouID string, before time.Time) (int64, error)
}

type costUsageRepository struct {
	db *gorm.DB
}

// NewCostUsageRepository creates a CostUsageRepository.
func NewCostUsageRepository(db *gorm.DB) CostUsageRepository {
	return &costUsageRepository{db: db}
}

// costInsertBatchSize bounds one multi-row insert (8 parameters each).
const costInsertBatchSize = 200

type costRowKey struct {
	month int64
	key   uuid.UUID
}

// sumCostRows adds the rows of the same (month, cost key) exactly and returns them in key order, so
// that two batches always lock the rows they share in the same order. The dimensions of the first
// row of a key are kept.
func sumCostRows(rows []models.CostUsage, now time.Time) ([]models.CostUsage, error) {
	sums := map[costRowKey]*models.CostUsage{}
	totals := map[costRowKey]*big.Rat{}
	for _, u := range rows {
		u.Month = u.Month.UTC()
		k := costRowKey{u.Month.UnixMicro(), u.CostKey}
		amount, ok := new(big.Rat).SetString(u.Cost)
		if !ok || amount.Sign() < 0 {
			return nil, fmt.Errorf("cost %s: amount is not a non-negative decimal", u.CostKey)
		}
		if sum, seen := sums[k]; seen {
			totals[k].Add(totals[k], amount)
			sum.MissingPriceRequests += u.MissingPriceRequests
			sum.UsageUnavailableRequests += u.UsageUnavailableRequests
			continue
		}
		u.UpdatedAt = now
		sums[k] = &u
		totals[k] = amount
	}
	out := make([]models.CostUsage, 0, len(sums))
	for k, u := range sums {
		u.Cost = utils.CanonicalDecimal(totals[k])
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Month.Equal(out[j].Month) {
			return out[i].Month.Before(out[j].Month)
		}
		return out[i].CostKey.String() < out[j].CostKey.String()
	})
	return out, nil
}

func (r *costUsageRepository) ApplyBatch(ctx context.Context, ouID, source string, seq int64, rows []models.CostUsage) (bool, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	batch, err := sumCostRows(rows, now)
	if err != nil {
		return false, err
	}
	applied := false
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		applied = false
		// The cursor is created at 0 if the sender is new; a concurrent delivery of the same batch
		// waits here for the first one to commit, then reads its last_seq.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&models.CostReportCursor{OUID: ouID, Source: source, LastSeq: 0, UpdatedAt: now}).Error; err != nil {
			return fmt.Errorf("failed to create cost report cursor: %w", err)
		}
		var cursor models.CostReportCursor
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("ou_id = ? AND source = ?", ouID, source).Take(&cursor).Error; err != nil {
			return fmt.Errorf("failed to lock cost report cursor: %w", err)
		}
		if seq <= cursor.LastSeq {
			return nil
		}
		for chunk := range slices.Chunk(batch, costInsertBatchSize) {
			if err := addCostRows(tx, ouID, chunk); err != nil {
				return err
			}
		}
		res := tx.Model(&models.CostReportCursor{}).Where("ou_id = ? AND source = ?", ouID, source).
			Updates(map[string]any{"last_seq": seq, "updated_at": now})
		if res.Error != nil {
			return fmt.Errorf("failed to advance cost report cursor: %w", res.Error)
		}
		if res.RowsAffected != 1 {
			return errors.New("cost report cursor vanished")
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

// addCostRows adds rows to their stored rows with one statement. The sum is exact: PostgreSQL adds
// the cost as numeric, and the result is stored without trailing zeros, as a gateway reports it.
func addCostRows(tx *gorm.DB, ouID string, rows []models.CostUsage) error {
	if len(rows) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("INSERT INTO cost_usages (ou_id, month, cost_key, dimensions, cost, missing_price_requests, usage_unavailable_requests, updated_at) VALUES ")
	args := make([]any, 0, len(rows)*8)
	for i, u := range rows {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("(?, ?, ?, ?::jsonb, ?, ?, ?, ?)")
		args = append(args, ouID, u.Month, u.CostKey, u.Dimensions, u.Cost, u.MissingPriceRequests, u.UsageUnavailableRequests, u.UpdatedAt)
	}
	sb.WriteString(` ON CONFLICT (ou_id, month, cost_key) DO UPDATE SET
 cost = trim_scale(cost_usages.cost::numeric + EXCLUDED.cost::numeric)::text,
 missing_price_requests = cost_usages.missing_price_requests + EXCLUDED.missing_price_requests,
 usage_unavailable_requests = cost_usages.usage_unavailable_requests + EXCLUDED.usage_unavailable_requests,
 updated_at = EXCLUDED.updated_at`)
	if err := tx.Exec(sb.String(), args...).Error; err != nil {
		return fmt.Errorf("failed to add cost usage: %w", err)
	}
	return nil
}

func (r *costUsageRepository) Since(ctx context.Context, ouID string, from time.Time) ([]models.CostUsage, error) {
	rows := []models.CostUsage{}
	if err := r.db.WithContext(ctx).Where("ou_id = ? AND month >= ?", ouID, from.UTC()).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read cost usage: %w", err)
	}
	return rows, nil
}

func (r *costUsageRepository) DeleteBefore(ctx context.Context, ouID string, before time.Time) (int64, error) {
	var deleted int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("ou_id = ? AND month < ?", ouID, before.UTC()).Delete(&models.CostUsage{})
		if res.Error != nil {
			return fmt.Errorf("failed to delete old cost usage: %w", res.Error)
		}
		deleted = res.RowsAffected
		idle := time.Now().UTC().Add(-CostCursorRetention)
		if err := tx.Where("ou_id = ? AND updated_at < ?", ouID, idle).Delete(&models.CostReportCursor{}).Error; err != nil {
			return fmt.Errorf("failed to delete idle cost report cursors: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
