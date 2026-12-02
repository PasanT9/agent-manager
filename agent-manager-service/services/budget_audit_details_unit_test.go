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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/audit"
)

// assertDeclaredDetailsOnly checks every record holds only keys its action declares and no value the
// request carried beyond them (names of channels, display names, attribute expressions).
func assertDeclaredDetailsOnly(t *testing.T, rec *recordingAuditor, forbidden ...string) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	require.NotEmpty(t, rec.events)
	for _, e := range rec.events {
		schema := audit.DetailSchema(e.Action)
		for key := range e.Details {
			assert.Contains(t, schema, key, "%s records an undeclared key", e.Action)
		}
		dump := fmt.Sprint(e.Details)
		assert.NotContains(t, dump, "[unsupported", "%s records a value of a type audit.Detail refuses", e.Action)
		for _, s := range forbidden {
			assert.NotContains(t, dump, s, "%s records request content", e.Action)
		}
	}
}

func TestBudgetAudit_RecordsDeclaredDetailsOnly(t *testing.T) {
	body := []string{"platform-slack", "API Platform on OpenAI (2026)", "request.auth.claims"}

	t.Run("create and update name the budget, period and action", func(t *testing.T) {
		f := newBudgetFixture(t)
		rec := &recordingAuditor{}
		req := validRequest()
		req.DisplayName = ptr("API Platform on OpenAI (2026)")

		created, err := f.svc.Create(auditCtx(rec), budgetOU, budgetOrg, "admin-1", kindOf(req))
		require.NoError(t, err)
		k := *created
		k.Status = nil
		k.Spec.Limit.Amount = "250.00"
		_, err = f.svc.Update(auditCtx(rec), budgetOU, budgetOrg, created.Metadata.Name, k)
		require.NoError(t, err)

		assertDeclaredDetailsOnly(t, rec, append(body, "250.00")...)
		for _, e := range rec.events {
			assert.Equal(t, created.Metadata.Name, e.Details["budgetName"])
			assert.Equal(t, string(created.Spec.Limit.Period), e.Details["period"])
			assert.Equal(t, string(created.Spec.Limit.Action), e.Details["action"])
		}
	})

	t.Run("delete names the budget only", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		rec := &recordingAuditor{}

		require.NoError(t, f.svc.Delete(auditCtx(rec), budgetOU, b.Name))

		assertDeclaredDetailsOnly(t, rec, body...)
		assert.Equal(t, map[string]any{"budgetName": b.Name}, rec.events[0].Details)
	})

	t.Run("import records counts and mode, not the file", func(t *testing.T) {
		f := newBudgetFixture(t)
		rec := &recordingAuditor{}
		csv := importHeader +
			`org-monthly-ceiling,Organization monthly ceiling,All LLM spend,5000.00,month,block,95,,,,,,,,,80;100,platform-slack,finance` + "\n"

		_, err := f.svc.Import(auditCtx(rec), budgetOU, budgetOrg, "admin-1", strings.NewReader(csv), BudgetImportOptions{})
		require.NoError(t, err)

		assertDeclaredDetailsOnly(t, rec, "Organization monthly ceiling", "All LLM spend", "platform-slack", "5000.00")
		d := rec.events[0].Details
		assert.EqualValues(t, 1, d["createdCount"])
		assert.Contains(t, d, "onExisting")
		assert.Contains(t, d, "dryRun")
	})
}
