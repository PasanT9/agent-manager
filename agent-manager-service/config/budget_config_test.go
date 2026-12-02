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

package config

import "testing"

func TestLoadEnvs_BudgetUsageFlushSeconds(t *testing.T) {
	for k, v := range map[string]string{
		"OPEN_CHOREO_BASE_URL": "http://localhost/api/v1",
		"DB_HOST":              "localhost",
		"DB_USER":              "unit",
		"DB_PASSWORD":          "unit",
		"DB_NAME":              "unit",
	} {
		t.Setenv(k, v)
	}

	t.Run("defaults to two seconds", func(t *testing.T) {
		t.Setenv("BUDGET_USAGE_FLUSH_SECONDS", "")
		loadEnvs()
		if got := config.BudgetUsageFlushSeconds; got != 2 {
			t.Errorf("BudgetUsageFlushSeconds = %d, want 2", got)
		}
	})

	t.Run("reads the override", func(t *testing.T) {
		t.Setenv("BUDGET_USAGE_FLUSH_SECONDS", "5")
		loadEnvs()
		if got := config.BudgetUsageFlushSeconds; got != 5 {
			t.Errorf("BudgetUsageFlushSeconds = %d, want 5", got)
		}
	})
}
