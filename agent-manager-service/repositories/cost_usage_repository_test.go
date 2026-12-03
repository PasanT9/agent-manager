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
	"strconv"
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

// costRow is a source's total in the month that is monthsAfterAugust months after 2026-08.
func costRow(ouID string, monthsAfterAugust int, key uuid.UUID, cost string, missing, unavailable int64) models.CostUsage {
	return models.CostUsage{
		OUID: ouID, Month: utcDay(2026, time.Month(8+monthsAfterAugust), 1), CostKey: key, Source: "redis-1",
		Dimensions: models.CostDimensions{"project": "support-bot", "llmProvider": "openai-provider", "model": "gpt-4.1"},
		Cost:       cost, MissingPriceRequests: missing, UsageUnavailableRequests: unavailable,
	}
}

func fromSource(source string, u models.CostUsage) models.CostUsage {
	u.Source = source
	return u
}

// costRows returns the organization's rows by cost key and source.
func costRows(t *testing.T, repo CostUsageRepository, ouID string) map[string]models.CostUsage {
	t.Helper()
	rows, err := repo.Since(context.Background(), ouID, utcDay(2026, 1, 1))
	require.NoError(t, err)
	out := map[string]models.CostUsage{}
	for _, r := range rows {
		out[r.CostKey.String()+"/"+r.Source] = r
	}
	require.Len(t, out, len(rows))
	return out
}

func ofSource(key uuid.UUID, source string) string { return key.String() + "/" + source }

func TestCostUsageRepository_RecordKeepsTheHigherTotalOfEachSource(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key, other := uuid.New(), uuid.New()
	record := func(rows ...models.CostUsage) { require.NoError(t, repo.Record(ctx, ouID, rows)) }

	record(costRow(ouID, 1, key, "12.50", 3, 1), costRow(ouID, 2, other, "0.000001", 0, 0))
	first := costRows(t, repo, ouID)[ofSource(key, "redis-1")]
	assert.Equal(t, "12.5", first.Cost, "stored without trailing zeros")

	record(costRow(ouID, 1, key, "12.50", 3, 1)) // repeated
	record(costRow(ouID, 1, key, "4.25", 1, 0))  // late
	assert.Equal(t, first, costRows(t, repo, ouID)[ofSource(key, "redis-1")], "not even written")

	record(costRow(ouID, 1, key, "100", 2, 4)) // "100" is higher than "12.5" as a number, not as text
	record(costRow(ouID, 1, key, "99", 5, 0))  // lower cost, higher count: each keeps its own maximum
	record(fromSource("redis-2", costRow(ouID, 1, key, "0.25", 1, 0)))

	got := costRows(t, repo, ouID)
	require.Len(t, got, 3, "one row per combination and source")
	assert.Equal(t, "100", got[ofSource(key, "redis-1")].Cost)
	assert.EqualValues(t, 5, got[ofSource(key, "redis-1")].MissingPriceRequests)
	assert.EqualValues(t, 4, got[ofSource(key, "redis-1")].UsageUnavailableRequests)
	assert.Equal(t, "0.25", got[ofSource(key, "redis-2")].Cost)
	assert.Equal(t, "0.000001", got[ofSource(other, "redis-1")].Cost)
	assert.Equal(t, utcDay(2026, 10, 1), got[ofSource(other, "redis-1")].Month.UTC())
	assert.Equal(t, models.CostDimensions{"project": "support-bot", "llmProvider": "openai-provider", "model": "gpt-4.1"}, got[ofSource(key, "redis-1")].Dimensions)
}

func TestCostUsageRepository_RowsOfOneSourceInABatchKeepTheHighest(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()

	require.NoError(t, repo.Record(ctx, ouID, []models.CostUsage{
		costRow(ouID, 1, key, "0.2", 2, 0), costRow(ouID, 1, key, "0.30", 1, 0), costRow(ouID, 1, key, "0.1", 0, 1),
	}))

	got := costRows(t, repo, ouID)[ofSource(key, "redis-1")]
	assert.Equal(t, "0.3", got.Cost)
	assert.EqualValues(t, 2, got.MissingPriceRequests)
	assert.EqualValues(t, 1, got.UsageUnavailableRequests)
}

// Writers racing on the same rows, in any order, end at the highest total.
func TestCostUsageRepository_ConcurrentWritersEndAtTheHighestTotal(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	keys := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	const writers, batches = 6, 25

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range batches {
				n := b
				if w%2 == 1 {
					n = batches - 1 - b // half of them report late totals first
				}
				rows := make([]models.CostUsage, len(keys))
				for i, k := range keys {
					rows[len(keys)-1-i] = costRow(ouID, 1, k, strconv.Itoa(n+1), int64(n), 0)
				}
				assert.NoError(t, repo.Record(ctx, ouID, rows))
			}
		}()
	}
	wg.Wait()

	for _, k := range keys {
		got := costRows(t, repo, ouID)[ofSource(k, "redis-1")]
		assert.Equal(t, "25", got.Cost)
		assert.EqualValues(t, batches-1, got.MissingPriceRequests)
	}
}

// A batch the database refuses changes nothing, not even the rows of an earlier insert of the same
// batch.
func TestCostUsageRepository_ADataErrorChangesNothing(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	// More rows than one insert takes, in an earlier month so that they are written first.
	batch := make([]models.CostUsage, 0, costInsertBatchSize+1)
	for range costInsertBatchSize {
		batch = append(batch, costRow(ouID, 1, uuid.New(), "1", 0, 0))
	}
	batch = append(batch, fromSource(strings.Repeat("s", 65), costRow(ouID, 2, uuid.New(), "1", 0, 0)))

	require.Error(t, repo.Record(ctx, ouID, batch))

	assert.Empty(t, costRows(t, repo, ouID))
}

// Months older than the retention window are deleted, per organization.
func TestCostUsageRepository_DeleteBefore(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	acme, globex := costTestOrg(t), costTestOrg(t)
	old, recent, foreign := uuid.New(), uuid.New(), uuid.New()
	require.NoError(t, repo.Record(ctx, acme, []models.CostUsage{costRow(acme, 0, old, "1.00", 0, 0), costRow(acme, 3, recent, "2.00", 0, 0)}))
	require.NoError(t, repo.Record(ctx, globex, []models.CostUsage{costRow(globex, 0, foreign, "3.00", 0, 0)}))

	deleted, err := repo.DeleteBefore(ctx, acme, utcDay(2026, 10, 1))
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)
	assert.Contains(t, costRows(t, repo, acme), ofSource(recent, "redis-1"))
	assert.NotContains(t, costRows(t, repo, acme), ofSource(old, "redis-1"))
	assert.Contains(t, costRows(t, repo, globex), ofSource(foreign, "redis-1"), "another organization's months stay")

	since, err := repo.Since(ctx, acme, utcDay(2026, 12, 1))
	require.NoError(t, err)
	assert.Empty(t, since)
}

func TestCostUsageRepository_TableHasItsKey(t *testing.T) {
	var cols []string
	require.NoError(t, db.GetDB().Raw(`SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
 WHERE i.indrelid = ?::regclass AND i.indisprimary ORDER BY a.attname`, "cost_usages").Scan(&cols).Error)
	assert.Equal(t, []string{"cost_key", "month", "ou_id", "source"}, cols)
}
