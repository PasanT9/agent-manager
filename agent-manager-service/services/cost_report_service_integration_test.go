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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
)

// A batch delivered several times at once is added once, and the total of several senders that
// resend is the sum of their distinct batches.
func TestCostReportService_ConcurrentResendsAreAddedOnce(t *testing.T) {
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	org := newExchangeOrg(t)
	svc := newExchangeCostService(now)
	var applied, duplicates atomic.Int32
	const senders, batches, deliveries = 4, 10, 5

	var wg sync.WaitGroup
	for s := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			source := []string{"sender-a", "sender-b", "sender-c", "sender-d"}[s]
			for seq := uint64(1); seq <= batches; seq++ {
				var same sync.WaitGroup
				for range deliveries {
					same.Add(1)
					go func() {
						defer same.Done()
						switch org.reportCost(t, svc, source, seq, juneCost(costKey1, "0.01", 0, 0)).Status {
						case "applied":
							applied.Add(1)
						case "duplicate":
							duplicates.Add(1)
						}
					}()
				}
				same.Wait()
			}
		}()
	}
	wg.Wait()

	assert.EqualValues(t, senders*batches, applied.Load())
	assert.EqualValues(t, senders*batches*(deliveries-1), duplicates.Load())
	rows, err := repositories.NewCostUsageRepository(db.GetDB()).Since(context.Background(), org.ouID, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "0.4", rows[0].Cost, "4 senders x 10 batches x 0.01")
}
