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

// Budgets cap LLM spend per period. A budget is the Budget kind stored whole; its usage
// rows hold the running totals gateways report, one per limit and period. A usage row belongs to a budget of its own organization: it
// references the budget by (ou_id, budget_id), as in amp-2.x.
var migration061 = migration{
	ID: 60,
	Migrate: func(db *gorm.DB) error {
		return db.Exec(`CREATE TABLE IF NOT EXISTS budgets (
 id UUID PRIMARY KEY,
 ou_id TEXT NOT NULL,
 name VARCHAR(255) NOT NULL,
 origin VARCHAR(16) NOT NULL,
 gateway_id UUID REFERENCES gateways(uuid) ON DELETE CASCADE,
 configuration JSONB NOT NULL,
 created_by VARCHAR(255),
 created_at TIMESTAMPTZ NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL,
 CONSTRAINT uq_budgets_ou_name UNIQUE (ou_id, name),
 CONSTRAINT uq_budgets_ou_id UNIQUE (ou_id, id),
 CONSTRAINT chk_budgets_origin CHECK (origin IN ('control_plane', 'gateway_api')),
 CONSTRAINT chk_budgets_gateway CHECK ((origin = 'gateway_api') = (gateway_id IS NOT NULL)));
 CREATE INDEX IF NOT EXISTS idx_budgets_gateway_id ON budgets(gateway_id);
 CREATE TABLE IF NOT EXISTS budget_usages (
 budget_id UUID NOT NULL,
 budget_usage_id UUID NOT NULL,
 ou_id TEXT NOT NULL,
 budget_usage JSONB NOT NULL,
 period_start TIMESTAMPTZ NOT NULL,
 spent VARCHAR(32) NOT NULL,
 unpriced_requests BIGINT NOT NULL,
 updated_at TIMESTAMPTZ NOT NULL,
 PRIMARY KEY (budget_id, budget_usage_id, period_start),
 CONSTRAINT fk_budget_usages_ou_id_budget_id FOREIGN KEY (ou_id, budget_id) REFERENCES budgets (ou_id, id) ON DELETE CASCADE);
 CREATE INDEX IF NOT EXISTS idx_budget_usages_ou_budget_period ON budget_usages(ou_id, budget_id, period_start);
 `).Error
	},
}
