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

package dbmigrations

import "gorm.io/gorm"

// Cost usages hold what LLM traffic cost per organization, month and combination of dimensions,
// as the sum of the cost increments gateways report. cost_report_cursors keeps, per organization and
// sender (a gateway controller process), the last applied batch number, so a batch is applied once.
// The dimensions (project, agent, apiKey,
// user, llmProvider, model) are one JSON object, a key absent when unknown, so a new dimension
// needs no migration.
var migration062 = migration{
	ID: 61,
	Migrate: func(db *gorm.DB) error {
		return db.Exec(`CREATE TABLE IF NOT EXISTS cost_usages (
 ou_id TEXT NOT NULL,
 month TIMESTAMPTZ NOT NULL,
 cost_key UUID NOT NULL,
 dimensions JSONB NOT NULL,
 cost VARCHAR(32) NOT NULL,
 missing_price_requests BIGINT NOT NULL,
 usage_unavailable_requests BIGINT NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (ou_id, month, cost_key));
 CREATE INDEX IF NOT EXISTS idx_cost_usages_month ON cost_usages(month);
 CREATE TABLE IF NOT EXISTS cost_report_cursors (
 ou_id TEXT NOT NULL,
 source VARCHAR(64) NOT NULL,
 last_seq BIGINT NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (ou_id, source));
 `).Error
	},
}
