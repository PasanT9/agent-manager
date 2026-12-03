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
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
)

// Totals delivered several times, out of order and from several connections at once end at the
// highest of each source, and the sources add up.
func TestCostReportService_ConcurrentResendsKeepTheHighestOfEachSource(t *testing.T) {
	now := time.Date(2026, time.June, 17, 9, 0, 0, 0, time.UTC)
	org := newExchangeOrg(t)
	svc := newExchangeCostService(now)
	require.NoError(t, svc.Start(context.Background()))
	const totals, deliveries = 10, 5

	var wg sync.WaitGroup
	for _, source := range []string{"redis-a", "redis-b", "controller-c", "controller-d"} {
		for n := 1; n <= totals; n++ {
			for range deliveries {
				wg.Add(1)
				go func() {
					defer wg.Done()
					row := fromSource(source, juneCost(costKey1, fmt.Sprintf("0.%02d", n), 0, 0))
					org.reportCost(t, svc, row)
				}()
			}
		}
	}
	wg.Wait()
	require.NoError(t, svc.Stop())

	rows, err := repositories.NewCostUsageRepository(db.GetDB()).Since(context.Background(), org.ouID, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, rows, 4, "one row per source")
	for _, r := range rows {
		assert.Equal(t, "0.1", r.Cost, r.Source)
	}
}
