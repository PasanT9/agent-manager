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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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
		assert.NoError(t, db.GetDB().Where("ou_id = ?", ouID).Delete(&models.CostReportCursor{}).Error)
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

func lastSeq(t *testing.T, ouID, source string) (int64, bool) {
	t.Helper()
	var cursors []models.CostReportCursor
	require.NoError(t, db.GetDB().Where("ou_id = ? AND source = ?", ouID, source).Find(&cursors).Error)
	if len(cursors) == 0 {
		return 0, false
	}
	return cursors[0].LastSeq, true
}

const srcA, srcB = "3f2b8c1e-9d4a-4e0b-8a57-6c1d2e3f4a5b", "9a1c7d20-55e4-4b0f-b3c1-0d6e8f2a7b41"

func TestCostUsageRepository_ApplyBatchAddsIncrements(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key, other := uuid.New(), uuid.New()

	applied, err := repo.ApplyBatch(ctx, ouID, srcA, 1, []models.CostUsage{costRow(ouID, 1, key, "12.50", 3, 1), costRow(ouID, 2, other, "0.000001", 0, 0)})
	require.NoError(t, err)
	assert.True(t, applied)
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 2, []models.CostUsage{costRow(ouID, 1, key, "0.25", 1, 1)})
	require.NoError(t, err)
	assert.True(t, applied)
	// Another sender adds to the same row.
	applied, err = repo.ApplyBatch(ctx, ouID, srcB, 1, []models.CostUsage{costRow(ouID, 1, key, "1.250", 0, 2)})
	require.NoError(t, err)
	assert.True(t, applied)

	got := costRows(t, repo, ouID)
	require.Len(t, got, 2)
	assert.Equal(t, "14", got[key].Cost, "12.50 + 0.25 + 1.250, stored without trailing zeros")
	assert.EqualValues(t, 4, got[key].MissingPriceRequests)
	assert.EqualValues(t, 4, got[key].UsageUnavailableRequests)
	assert.Equal(t, "0.000001", got[other].Cost)
	assert.Equal(t, utcDay(2026, 10, 1), got[other].Month.UTC())
	// The dimensions of the stored row stay.
	assert.Equal(t, models.CostDimensions{"project": "support-bot", "llmProvider": "openai-provider", "model": "gpt-4.1"}, got[key].Dimensions)
	seq, ok := lastSeq(t, ouID, srcA)
	assert.True(t, ok)
	assert.EqualValues(t, 2, seq)
	seq, _ = lastSeq(t, ouID, srcB)
	assert.EqualValues(t, 1, seq)
}

func TestCostUsageRepository_ADuplicateOrStaleBatchAddsNothing(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()
	for seq := int64(1); seq <= 3; seq++ {
		applied, err := repo.ApplyBatch(ctx, ouID, srcA, seq, []models.CostUsage{costRow(ouID, 1, key, "1.00", 1, 0)})
		require.NoError(t, err)
		require.True(t, applied)
	}

	for _, seq := range []int64{3, 2, 1} { // the same batch again, and older ones
		applied, err := repo.ApplyBatch(ctx, ouID, srcA, seq, []models.CostUsage{costRow(ouID, 1, key, "100.00", 100, 100)})
		require.NoError(t, err)
		assert.False(t, applied, "seq %d", seq)
	}

	got := costRows(t, repo, ouID)[key]
	assert.Equal(t, "3", got.Cost)
	assert.EqualValues(t, 3, got.MissingPriceRequests)
	seq, _ := lastSeq(t, ouID, srcA)
	assert.EqualValues(t, 3, seq, "the cursor does not move back")
}

func TestCostUsageRepository_AGapInSeqIsAccepted(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()

	// Control plane data loss: the sender is at 40 and this control plane has never seen it.
	applied, err := repo.ApplyBatch(ctx, ouID, srcA, 40, []models.CostUsage{costRow(ouID, 1, key, "2.00", 0, 0)})
	require.NoError(t, err)
	assert.True(t, applied)
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 42, []models.CostUsage{costRow(ouID, 1, key, "3.00", 0, 0)})
	require.NoError(t, err)
	assert.True(t, applied)
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 41, []models.CostUsage{costRow(ouID, 1, key, "9.00", 0, 0)})
	require.NoError(t, err)
	assert.False(t, applied, "a batch below the cursor is a duplicate")

	assert.Equal(t, "5", costRows(t, repo, ouID)[key].Cost)
}

func TestCostUsageRepository_RowsOfOneKeyInABatchAreSummed(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key := uuid.New()

	_, err := repo.ApplyBatch(ctx, ouID, srcA, 1, []models.CostUsage{
		costRow(ouID, 1, key, "0.1", 1, 0), costRow(ouID, 1, key, "0.2", 1, 0), costRow(ouID, 1, key, "0.3", 0, 1),
	})
	require.NoError(t, err)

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

	for seq := int64(1); seq <= 2000; seq++ { // 2000 batches x 500 rows = 1,000,000 increments
		applied, err := repo.ApplyBatch(ctx, ouID, srcA, seq, batch)
		require.NoError(t, err)
		require.True(t, applied)
	}

	got := costRows(t, repo, ouID)[key]
	assert.Equal(t, "1", got.Cost)
	assert.EqualValues(t, 1_000_000, got.MissingPriceRequests)
}

// Several deliveries of the same (source, seq) at once apply exactly once.
func TestCostUsageRepository_ConcurrentDeliveriesOfOneBatchApplyOnce(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	for round := range 5 {
		ouID := costTestOrg(t) // a new sender each round: the first-batch race is the sharpest
		key := uuid.New()
		var appliedCount, duplicates atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				applied, err := repo.ApplyBatch(ctx, ouID, srcA, 1, []models.CostUsage{costRow(ouID, 1, key, "2.50", 1, 0)})
				if !assert.NoError(t, err) {
					return
				}
				if applied {
					appliedCount.Add(1)
				} else {
					duplicates.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()

		assert.EqualValues(t, 1, appliedCount.Load(), "round %d", round)
		assert.EqualValues(t, 7, duplicates.Load(), "round %d", round)
		got := costRows(t, repo, ouID)[key]
		assert.Equal(t, "2.5", got.Cost, "round %d", round)
		assert.EqualValues(t, 1, got.MissingPriceRequests, "round %d", round)
	}
}

// Senders race on the same rows with their own sequences, and resend batches at random; the total
// is the sum of the distinct batches.
func TestCostUsageRepository_ConcurrentSendersWithResendsEndAtTheExactTotal(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	keys := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	const senders, batches = 6, 25

	var wg sync.WaitGroup
	for s := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			source := fmt.Sprintf("sender-%d", s)
			for seq := int64(1); seq <= batches; seq++ {
				rows := make([]models.CostUsage, len(keys))
				for i, k := range keys {
					rows[i] = costRow(ouID, 1, k, "0.01", 1, 0)
				}
				for range 1 + int(seq)%3 { // delivered one to three times
					_, err := repo.ApplyBatch(ctx, ouID, source, seq, rows)
					assert.NoError(t, err)
				}
			}
		}()
	}
	wg.Wait()

	for _, k := range keys {
		got := costRows(t, repo, ouID)[k]
		assert.Equal(t, "1.5", got.Cost, "6 senders x 25 batches x 0.01")
		assert.EqualValues(t, senders*batches, got.MissingPriceRequests)
	}
}

// A failure after the rows were written leaves rows and cursor as they were; the retry applies
// the batch once. The failure is a trigger that refuses the cursor update, as a database error
// at the end of the transaction would.
func TestCostUsageRepository_AFailedTransactionChangesNothingAndTheRetryAppliesOnce(t *testing.T) {
	ctx := context.Background()
	gdb := db.GetDB()
	repo := NewCostUsageRepository(gdb)
	ouID := costTestOrg(t)
	key := uuid.New()
	suffix := strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	require.NoError(t, gdb.Exec(fmt.Sprintf(`CREATE TABLE qa_cursor_fail_%[1]s (ou_id TEXT PRIMARY KEY);
CREATE FUNCTION qa_cursor_fail_%[1]s_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS (SELECT 1 FROM qa_cursor_fail_%[1]s WHERE ou_id = NEW.ou_id) THEN RAISE EXCEPTION 'injected failure'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER qa_cursor_fail_%[1]s_trg BEFORE UPDATE ON cost_report_cursors FOR EACH ROW EXECUTE FUNCTION qa_cursor_fail_%[1]s_fn();`, suffix)).Error)
	t.Cleanup(func() {
		assert.NoError(t, gdb.Exec(fmt.Sprintf(`DROP TRIGGER qa_cursor_fail_%[1]s_trg ON cost_report_cursors;
DROP FUNCTION qa_cursor_fail_%[1]s_fn(); DROP TABLE qa_cursor_fail_%[1]s;`, suffix)).Error)
	})
	batch := []models.CostUsage{costRow(ouID, 1, key, "4.00", 2, 0)}
	applied, err := repo.ApplyBatch(ctx, ouID, srcA, 1, batch)
	require.NoError(t, err)
	require.True(t, applied)

	require.NoError(t, gdb.Exec(fmt.Sprintf(`INSERT INTO qa_cursor_fail_%s VALUES (?)`, suffix), ouID).Error)
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 2, []models.CostUsage{costRow(ouID, 1, key, "1.00", 1, 0), costRow(ouID, 1, uuid.New(), "9.00", 0, 0)})
	require.Error(t, err, "the failure is returned: no acknowledgement may follow")
	assert.False(t, applied)

	rows := costRows(t, repo, ouID)
	require.Len(t, rows, 1, "no new row")
	assert.Equal(t, "4", rows[key].Cost, "the rows written before the failure were rolled back")
	assert.EqualValues(t, 2, rows[key].MissingPriceRequests)
	seq, _ := lastSeq(t, ouID, srcA)
	assert.EqualValues(t, 1, seq, "the cursor did not move")

	// The database is fine again: the gateway sends the same batch.
	require.NoError(t, gdb.Exec(fmt.Sprintf(`DELETE FROM qa_cursor_fail_%s`, suffix)).Error)
	extra := uuid.New()
	retry := []models.CostUsage{costRow(ouID, 1, key, "1.00", 1, 0), costRow(ouID, 1, extra, "9.00", 0, 0)}
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 2, retry)
	require.NoError(t, err)
	assert.True(t, applied)
	applied, err = repo.ApplyBatch(ctx, ouID, srcA, 2, retry)
	require.NoError(t, err)
	assert.False(t, applied)
	rows = costRows(t, repo, ouID)
	assert.Equal(t, "5", rows[key].Cost)
	assert.Equal(t, "9", rows[extra].Cost)
}

// A batch the database refuses (a sum that no longer fits the cost column) changes nothing.
func TestCostUsageRepository_ADataErrorChangesNothing(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	ouID := costTestOrg(t)
	key, good := uuid.New(), uuid.New()
	big := "1" + strings.Repeat("0", 31) // 32 characters: fits; adding 32 nines does not
	_, err := repo.ApplyBatch(ctx, ouID, srcA, 1, []models.CostUsage{costRow(ouID, 1, key, big, 0, 0)})
	require.NoError(t, err)

	_, err = repo.ApplyBatch(ctx, ouID, srcA, 2, []models.CostUsage{costRow(ouID, 1, good, "1", 0, 0), costRow(ouID, 1, key, strings.Repeat("9", 32), 0, 0)})

	require.Error(t, err)
	rows := costRows(t, repo, ouID)
	assert.NotContains(t, rows, good)
	assert.Equal(t, big, rows[key].Cost)
	seq, _ := lastSeq(t, ouID, srcA)
	assert.EqualValues(t, 1, seq)
}

// The cursor lives in the database: a new repository (a new service instance, a restart) knows it.
func TestCostUsageRepository_TheCursorSurvivesANewInstance(t *testing.T) {
	ctx := context.Background()
	ouID := costTestOrg(t)
	key := uuid.New()
	_, err := NewCostUsageRepository(db.GetDB()).ApplyBatch(ctx, ouID, srcA, 5, []models.CostUsage{costRow(ouID, 1, key, "1.00", 0, 0)})
	require.NoError(t, err)

	applied, err := NewCostUsageRepository(db.GetDB()).ApplyBatch(ctx, ouID, srcA, 5, []models.CostUsage{costRow(ouID, 1, key, "1.00", 0, 0)})

	require.NoError(t, err)
	assert.False(t, applied)
	assert.Equal(t, "1", costRows(t, NewCostUsageRepository(db.GetDB()), ouID)[key].Cost)
}

// The same source id in two organizations never mixes.
func TestCostUsageRepository_SameSourceInTwoOrganizations(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	acme, globex := costTestOrg(t), costTestOrg(t)
	key := uuid.New()

	for _, step := range []struct {
		ou   string
		seq  int64
		cost string
		want bool
	}{{acme, 1, "9.00", true}, {globex, 1, "2.00", true}, {acme, 2, "2.00", true}, {globex, 1, "2.00", false}} {
		applied, err := repo.ApplyBatch(ctx, step.ou, srcA, step.seq, []models.CostUsage{costRow(step.ou, 1, key, step.cost, 0, 0)})
		require.NoError(t, err)
		assert.Equal(t, step.want, applied)
	}

	assert.Equal(t, "11", costRows(t, repo, acme)[key].Cost)
	assert.Equal(t, "2", costRows(t, repo, globex)[key].Cost)
	seq, _ := lastSeq(t, acme, srcA)
	assert.EqualValues(t, 2, seq)
	seq, _ = lastSeq(t, globex, srcA)
	assert.EqualValues(t, 1, seq)
}

// Months older than the retention window are deleted, per organization; cursors idle for 60 days go
// with them, recent ones stay.
func TestCostUsageRepository_DeleteBefore(t *testing.T) {
	ctx := context.Background()
	repo := NewCostUsageRepository(db.GetDB())
	acme, globex := costTestOrg(t), costTestOrg(t)
	old, recent, foreign := uuid.New(), uuid.New(), uuid.New()
	for _, b := range []struct {
		ou     string
		source string
		rows   []models.CostUsage
	}{
		{acme, "idle", []models.CostUsage{costRow(acme, 0, old, "1.00", 0, 0), costRow(acme, 3, recent, "2.00", 0, 0)}},
		{acme, "active", nil},
		{globex, "idle", []models.CostUsage{costRow(globex, 0, foreign, "3.00", 0, 0)}},
	} {
		_, err := repo.ApplyBatch(ctx, b.ou, b.source, 1, b.rows)
		require.NoError(t, err)
	}
	longAgo := time.Now().Add(-CostCursorRetention - time.Hour)
	require.NoError(t, db.GetDB().Exec(`UPDATE cost_report_cursors SET updated_at = ? WHERE source = 'idle' AND ou_id IN (?, ?)`, longAgo, acme, globex).Error)

	deleted, err := repo.DeleteBefore(ctx, acme, utcDay(2026, 10, 1))
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)
	assert.Contains(t, costRows(t, repo, acme), recent)
	assert.NotContains(t, costRows(t, repo, acme), old)
	assert.Contains(t, costRows(t, repo, globex), foreign, "another organization's months stay")
	_, ok := lastSeq(t, acme, "idle")
	assert.False(t, ok, "the idle cursor is purged")
	_, ok = lastSeq(t, acme, "active")
	assert.True(t, ok, "a cursor updated lately stays")
	_, ok = lastSeq(t, globex, "idle")
	assert.True(t, ok, "another organization's cursors stay")

	since, err := repo.Since(ctx, acme, utcDay(2026, 12, 1))
	require.NoError(t, err)
	assert.Empty(t, since)
}

func TestCostUsageRepository_TablesHaveTheirKeys(t *testing.T) {
	keyOf := func(table string) []string {
		var cols []string
		require.NoError(t, db.GetDB().Raw(`SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
 WHERE i.indrelid = ?::regclass AND i.indisprimary ORDER BY a.attname`, table).Scan(&cols).Error)
		return cols
	}
	assert.Equal(t, []string{"cost_key", "month", "ou_id"}, keyOf("cost_usages"), "no source column in the key")
	assert.Equal(t, []string{"ou_id", "source"}, keyOf("cost_report_cursors"))
	var n int
	require.NoError(t, db.GetDB().Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'cost_usages' AND column_name = 'source'`).Scan(&n).Error)
	assert.Zero(t, n)
}
