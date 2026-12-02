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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/models"
)

func costTestOrg(t *testing.T) string {
	t.Helper()
	ouID := "ou-" + uuid.NewString()[:8]
	t.Cleanup(func() {
		assert.NoError(t, db.GetDB().Where("ou_id = ?", ouID).Delete(&models.CostUsage{}).Error)
	})
	return ouID
}

// costRow is an increment of the month that is monthsAfterAugust months after 2026-08.
func costRow(ouID string, monthsAfterAugust int, key uuid.UUID, cost string, missing, unavailable int64) models.CostUsage {
	return models.CostUsage{
		OUID: ouID, Month: utcDay(2026, time.Month(8+monthsAfterAugust), 1), CostKey: key,
		Dimensions: models.CostDimensions{"project": "support-bot", "llmProvider": "openai-provider", "model": "gpt-4.1"},
		Cost:       cost, MissingPriceRequests: missing, UsageUnavailableRequests: unavailable,
	}
}

// costRows returns the organization's rows by cost key; a key has one row.
func costRows(t *testing.T, repo CostUsageRepository, ouID string) map[uuid.UUID]models.CostUsage {
	t.Helper()
	rows, err := repo.Since(context.Background(), ouID, utcDay(2026, 1, 1))
	require.NoError(t, err)
	out := map[uuid.UUID]models.CostUsage{}
	for _, r := range rows {
		_, dup := out[r.CostKey]
		require.False(t, dup, "cost key %s has more than one row", r.CostKey)
		out[r.CostKey] = r
	}
	return out
}

func TestCostUsageRepository_AddAddsIncrements(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key, other := uuid.New(), uuid.New()

	require.NoError(t, repo.Add(ctx, ouID, []models.CostUsage{costRow(ouID, 1, key, "12.50", 3, 1), costRow(ouID, 2, other, "0.000001", 0, 0)}))
	require.NoError(t, repo.Add(ctx, ouID, []models.CostUsage{costRow(ouID, 1, key, "0.25", 1, 1)}))
	require.NoError(t, repo.Add(ctx, ouID, []models.CostUsage{costRow(ouID, 1, key, "1.250", 0, 2)}))

	got := costRows(t, repo, ouID)
	require.Len(t, got, 2)
	assert.Equal(t, "14", got[key].Cost, "12.50 + 0.25 + 1.250, stored without trailing zeros")
	assert.EqualValues(t, 4, got[key].MissingPriceRequests)
	assert.EqualValues(t, 4, got[key].UsageUnavailableRequests)
	assert.Equal(t, "0.000001", got[other].Cost)
	assert.Equal(t, utcDay(2026, 10, 1), got[other].Month.UTC())
	// The dimensions of the stored row stay.
	assert.Equal(t, models.CostDimensions{"project": "support-bot", "llmProvider": "openai-provider", "model": "gpt-4.1"}, got[key].Dimensions)
}

func TestCostUsageRepository_RowsOfOneKeyInABatchAreSummed(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()

	require.NoError(t, repo.Add(ctx, ouID, []models.CostUsage{
		costRow(ouID, 1, key, "0.1", 1, 0), costRow(ouID, 1, key, "0.2", 1, 0), costRow(ouID, 1, key, "0.3", 0, 1),
	}))

	got := costRows(t, repo, ouID)[key]
	assert.Equal(t, "0.6", got.Cost, "exact: 0.1 + 0.2 + 0.3, never floating point")
	assert.EqualValues(t, 2, got.MissingPriceRequests)
	assert.EqualValues(t, 1, got.UsageUnavailableRequests)
}

// A million increments of 0.000001 add up to exactly 1.
func TestCostUsageRepository_SequentialBatchesAddUpExactly(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()
	batch := make([]models.CostUsage, 500)
	for i := range batch {
		batch[i] = costRow(ouID, 1, key, "0.000001", 1, 0)
	}

	for range 2000 { // 2000 batches x 500 rows = 1,000,000 increments
		require.NoError(t, repo.Add(ctx, ouID, batch))
	}

	got := costRows(t, repo, ouID)[key]
	assert.Equal(t, "1", got.Cost)
	assert.EqualValues(t, 1_000_000, got.MissingPriceRequests)
}

// Writers racing on the same rows lose no increment.
func TestCostUsageRepository_ConcurrentAddsEndAtTheExactTotal(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	keys := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	const writers, batches = 6, 25

	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range batches {
				rows := make([]models.CostUsage, len(keys))
				for i, k := range keys {
					rows[i] = costRow(ouID, 1, k, "0.01", 1, 0)
				}
				assert.NoError(t, repo.Add(ctx, ouID, rows))
			}
		}()
	}
	wg.Wait()

	for _, k := range keys {
		got := costRows(t, repo, ouID)[k]
		assert.Equal(t, "1.5", got.Cost, "6 writers x 25 batches x 0.01")
		assert.EqualValues(t, writers*batches, got.MissingPriceRequests)
	}
}

// A batch the database refuses (a sum that no longer fits the cost column) changes nothing, not even
// the rows of an earlier insert of the same batch.
func TestCostUsageRepository_ADataErrorChangesNothing(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()
	big := "1" + strings.Repeat("0", 31) // 32 characters: fits; adding 32 nines does not
	require.NoError(t, repo.Add(ctx, ouID, []models.CostUsage{costRow(ouID, 2, key, big, 0, 0)}))
	// More rows than one insert takes, in an earlier month so that they are written first.
	batch := make([]models.CostUsage, 0, costInsertBatchSize+1)
	for range costInsertBatchSize {
		batch = append(batch, costRow(ouID, 1, uuid.New(), "1", 0, 0))
	}
	batch = append(batch, costRow(ouID, 2, key, strings.Repeat("9", 32), 0, 0))

	require.Error(t, repo.Add(ctx, ouID, batch))

	rows := costRows(t, repo, ouID)
	require.Len(t, rows, 1, "no new row")
	assert.Equal(t, big, rows[key].Cost)
}

// Months older than the retention window are deleted, per organization.
func TestCostUsageRepository_DeleteBefore(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	acme, globex := costTestOrg(t), costTestOrg(t)
	old, recent, foreign := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, repo.Add(ctx, acme, []models.CostUsage{costRow(acme, 0, old, "1.00", 0, 0), costRow(acme, 3, recent, "2.00", 0, 0)}))
	require.NoError(t, repo.Add(ctx, globex, []models.CostUsage{costRow(globex, 0, foreign, "3.00", 0, 0)}))

	deleted, err := repo.DeleteBefore(ctx, acme, utcDay(2026, 10, 1))
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)
	assert.Contains(t, costRows(t, repo, acme), recent)
	assert.NotContains(t, costRows(t, repo, acme), old)
	assert.Contains(t, costRows(t, repo, globex), foreign, "another organization's months stay")

	since, err := repo.Since(ctx, acme, utcDay(2026, 12, 1))
	require.NoError(t, err)
	assert.Empty(t, since)
}

func TestCostUsageRepository_TableHasItsKey(t *testing.T) {
	var cols []string
	require.NoError(t, db.GetDB().Raw(`SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
 WHERE i.indrelid = ?::regclass AND i.indisprimary ORDER BY a.attname`, "cost_usages").Scan(&cols).Error)
	assert.Equal(t, []string{"cost_key", "month", "ou_id"}, cols, "no source column in the key")
}
