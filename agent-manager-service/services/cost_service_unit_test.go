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
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

func str(s string) *string { return &s }

func costUsageRow(month string, project, agent, apiKey, user *string, provider string, model *string, cost string, missing, unavailable int64) models.CostUsage {
	m, err := time.Parse("2006-01", month)
	if err != nil {
		panic(err)
	}
	dims := models.CostDimensions{models.CostDimLLMProvider: provider}
	for k, v := range map[string]*string{
		models.CostDimProject: project, models.CostDimAgent: agent, models.CostDimAPIKey: apiKey,
		models.CostDimUser: user, models.CostDimModel: model,
	} {
		if v != nil { // an unknown dimension has no key
			dims[k] = *v
		}
	}
	return models.CostUsage{
		OUID: "ou-wso2", Month: m, CostKey: uuid.New(), Dimensions: dims,
		Cost: cost, MissingPriceRequests: missing, UsageUnavailableRequests: unavailable,
	}
}

// costFixtureRows are three months of the WSO2 organization's LLM traffic.
func costFixtureRows() []models.CostUsage {
	return []models.CostUsage{
		costUsageRow("2026-09", str("customer-support"), str("refund-agent"), str("support-key"), str("alice@wso2.com"), "openai", str("gpt-4o"), "120.50", 0, 0),
		costUsageRow("2026-10", str("customer-support"), str("refund-agent"), str("support-key"), str("alice@wso2.com"), "openai", str("gpt-4o"), "130.25", 2, 0),
		costUsageRow("2026-11", str("customer-support"), str("refund-agent"), str("support-key"), str("bob@wso2.com"), "openai", str("gpt-4o"), "0.000125", 0, 1),
		costUsageRow("2026-11", str("customer-support"), str("triage-agent"), str("support-key"), str("alice@wso2.com"), "anthropic", str("claude-sonnet-4-5"), "75.10", 5, 0),
		costUsageRow("2026-10", str("sales-assistant"), str("triage-agent"), str("sales-key"), nil, "anthropic", str("claude-sonnet-4-5"), "40.00", 0, 3),
		costUsageRow("2026-11", nil, nil, nil, nil, "openai", nil, "1.5", 0, 0),
	}
}

func newCostFixture(t *testing.T, rows []models.CostUsage) (CostService, *time.Time) {
	t.Helper()
	var since time.Time
	repo := &repomocks.CostUsageRepositoryMock{
		SinceFunc: func(_ context.Context, ouID string, from time.Time) ([]models.CostUsage, error) {
			require.Equal(t, "ou-wso2", ouID)
			since = from
			return rows, nil
		},
	}
	s := NewCostService(repo).(*costService)
	s.now = func() time.Time { return time.Date(2026, time.November, 17, 9, 0, 0, 0, time.UTC) }
	return s, &since
}

func TestCostService_OrganizationReportSumsEveryMonthAndNamesTheOrganization(t *testing.T) {
	s, since := newCostFixture(t, costFixtureRows())

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "", nil)

	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC), *since, "the window is the last 3 UTC months")
	require.Len(t, report.CostByGroup, 1)
	g := report.CostByGroup[0]
	assert.Equal(t, "wso2", g.GetId())
	assert.Equal(t, "367.350125", g.Cost, "exact to 6 decimals")
	assert.Equal(t, spec.UnpricedRequests{MissingPrice: 7, UsageUnavailable: 4}, g.UnpricedRequests)
	assert.Equal(t, []spec.MonthlyCost{
		{Month: "2026-09", Cost: "120.50"},
		{Month: "2026-10", Cost: "170.25"},
		{Month: "2026-11", Cost: "76.600125"},
	}, g.Monthly)
}

func TestCostService_GroupsAreSortedByTotalThenName(t *testing.T) {
	s, _ := newCostFixture(t, costFixtureRows())

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "llmProvider", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 2)
	assert.Equal(t, "openai", report.CostByGroup[0].GetId())
	assert.Equal(t, "252.250125", report.CostByGroup[0].Cost)
	assert.Equal(t, "anthropic", report.CostByGroup[1].GetId())
	assert.Equal(t, "115.10", report.CostByGroup[1].Cost)

	tied := []models.CostUsage{
		costUsageRow("2026-11", str("sales-assistant"), nil, nil, nil, "openai", nil, "10.00", 0, 0),
		costUsageRow("2026-11", str("customer-support"), nil, nil, nil, "openai", nil, "10.00", 0, 0),
	}
	s, _ = newCostFixture(t, tied)
	report, err = s.Costs(context.Background(), "ou-wso2", "wso2", "project", nil)
	require.NoError(t, err)
	assert.Equal(t, "customer-support", report.CostByGroup[0].GetId(), "equal totals go by name")
}

func TestCostService_AgentGroupsCarryTheirProjectAndKeepSameNamedAgentsApart(t *testing.T) {
	s, _ := newCostFixture(t, costFixtureRows())

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "agent", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 4)
	type entry struct{ project, id, cost string }
	var got []entry
	for _, g := range report.CostByGroup {
		got = append(got, entry{g.GetProject(), g.GetId(), g.Cost})
	}
	assert.Equal(t, []entry{
		{"customer-support", "refund-agent", "250.750125"},
		{"customer-support", "triage-agent", "75.10"},
		{"sales-assistant", "triage-agent", "40.00"},
		{"", "", "1.50"},
	}, got)
	assert.False(t, report.CostByGroup[3].Id.IsSet() && report.CostByGroup[3].Id.Get() != nil, "traffic of no agent has a null id")
	assert.Nil(t, report.CostByGroup[3].Project)
}

func TestCostService_RowsWithoutAValueAreOneGroupWithANullID(t *testing.T) {
	s, _ := newCostFixture(t, costFixtureRows())

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "user", nil)

	require.NoError(t, err)
	var nullGroup *spec.CostByGroup
	for i := range report.CostByGroup {
		if report.CostByGroup[i].Id.Get() == nil {
			nullGroup = &report.CostByGroup[i]
		}
	}
	require.NotNil(t, nullGroup)
	assert.Equal(t, "41.50", nullGroup.Cost, "the sales and unattributed rows, with no user")
}

func TestCostService_FiltersAndAcrossTypesOrWithinOne(t *testing.T) {
	s, _ := newCostFixture(t, costFixtureRows())

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "model",
		[]string{"project:customer-support", "llmProvider:openai,anthropic", "model:gpt-4o,claude-sonnet-4-5"})
	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 2)
	assert.Equal(t, "gpt-4o", report.CostByGroup[0].GetId())
	assert.Equal(t, "claude-sonnet-4-5", report.CostByGroup[1].GetId())
	assert.Equal(t, "75.10", report.CostByGroup[1].Cost, "the sales-assistant row fails the project filter")

	report, err = s.Costs(context.Background(), "ou-wso2", "wso2", "", []string{"agent:customer-support/triage-agent"})
	require.NoError(t, err)
	assert.Equal(t, "75.10", report.CostByGroup[0].Cost, "an agent filter names project/agent, so sales-assistant/triage-agent is out")

	report, err = s.Costs(context.Background(), "ou-wso2", "wso2", "", []string{"project:finance-bot"})
	require.NoError(t, err)
	assert.Empty(t, report.CostByGroup, "no match is an empty report, not an error")
}

func TestCostService_UnpricedRequestsAreCountedByReasonAndAddNoCost(t *testing.T) {
	rows := []models.CostUsage{
		costUsageRow("2026-11", str("customer-support"), nil, nil, nil, "openai", str("gpt-5-preview"), "0.00", 12, 0),
		costUsageRow("2026-11", str("customer-support"), nil, nil, nil, "anthropic", str("claude-sonnet-4-5"), "0.00", 0, 4),
	}
	s, _ := newCostFixture(t, rows)

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "project", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Equal(t, "0.00", report.CostByGroup[0].Cost)
	assert.Equal(t, spec.UnpricedRequests{MissingPrice: 12, UsageUnavailable: 4}, report.CostByGroup[0].UnpricedRequests)
}

func TestCostService_RefusesBadGroupByAndFilters(t *testing.T) {
	s, _ := newCostFixture(t, nil)
	tooMany := make([]string, 11)
	for i := range tooMany {
		tooMany[i] = "model:gpt-4o"
	}
	for name, tt := range map[string]struct {
		groupBy string
		filters []string
		field   string
	}{
		"unknown groupBy":           {"team", nil, "groupBy"},
		"organization not a filter": {"", []string{"organization:wso2"}, "filter"},
		"unknown filter type":       {"", []string{"team:payments"}, "filter"},
		"no colon":                  {"", []string{"gpt-4o"}, "filter"},
		"empty values":              {"", []string{"model:"}, "filter"},
		"only blank values":         {"", []string{"model: , "}, "filter"},
		"agent without project":     {"", []string{"agent:refund-agent"}, "filter"},
		"more than ten filters":     {"", tooMany, "filter"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.Costs(context.Background(), "ou-wso2", "wso2", tt.groupBy, tt.filters)

			var be *BudgetError
			require.ErrorAs(t, err, &be)
			assert.Equal(t, utils.ErrCodeValidation, be.Code)
			assert.Equal(t, tt.field, be.Field)
		})
	}
}

func TestCostService_ReadErrorIsWrappedNotMaskedAsNotFound(t *testing.T) {
	boom := errors.New("connection reset by peer")
	s := NewCostService(&repomocks.CostUsageRepositoryMock{
		SinceFunc: func(context.Context, string, time.Time) ([]models.CostUsage, error) { return nil, boom },
	})

	_, err := s.Costs(context.Background(), "ou-wso2", "wso2", "", nil)

	assert.ErrorIs(t, err, boom)
	var be *BudgetError
	assert.False(t, errors.As(err, &be), "a database failure is not a refusal")
}

// TestCostService_AgentFilterMessage keeps the text the amp-2.x control plane answers with.
func TestCostService_AgentFilterMessage(t *testing.T) {
	s, _ := newCostFixture(t, nil)

	_, err := s.Costs(context.Background(), "ou-wso2", "wso2", "", []string{"agent:refund-agent"})

	var be *BudgetError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, "Query is invalid", be.Message)
	assert.Equal(t, "filter", be.Field)
}

// Only the whitelisted names map to dimension keys; anything else, including the old column names
// and a key that is stored but not whitelisted, is refused before the repository is asked.
func TestCostService_OnlyWhitelistedNamesReachTheDimensions(t *testing.T) {
	repo := &repomocks.CostUsageRepositoryMock{
		SinceFunc: func(context.Context, string, time.Time) ([]models.CostUsage, error) {
			t.Fatal("a refused groupBy or filter must not read anything")
			return nil, nil
		},
	}
	s := NewCostService(repo)
	for _, name := range []string{"user_id", "api_key", "llm_provider", "dimensions", "region", "model'; DROP TABLE cost_usages; --", "dimensions->>'model'"} {
		_, err := s.Costs(context.Background(), "ou-wso2", "wso2", name, nil)
		var be *BudgetError
		require.ErrorAs(t, err, &be, name)
		assert.Equal(t, "groupBy", be.Field)
		_, err = s.Costs(context.Background(), "ou-wso2", "wso2", "", []string{name + ":gpt-4.1"})
		require.ErrorAs(t, err, &be, name)
		assert.Equal(t, "filter", be.Field)
	}
	assert.Equal(t, map[string]string{
		"project": "project", "agent": "agent", "apiKey": "apiKey", "environment": "environment", "user": "user",
		"llmProvider": "llmProvider", "model": "model",
	}, costDimensionKey)
}

// A row with a key that is not whitelisted is still summed, and the key changes no group.
func TestCostService_UnknownStoredKeysAreIgnored(t *testing.T) {
	row := costUsageRow("2026-11", str("customer-support"), nil, nil, nil, "openai", str("gpt-4.1"), "2.00", 0, 0)
	row.Dimensions["region"] = "eu-west"
	s, _ := newCostFixture(t, []models.CostUsage{row})
	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "model", []string{"project:customer-support"})
	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Equal(t, "gpt-4.1", report.CostByGroup[0].GetId())
	assert.Equal(t, "2.00", report.CostByGroup[0].Cost)
}

// withKey gives a row its own cost key: the gateway names one key per combination, and rows of
// several keys can fall into one group (for example after a dimension is added), so the report
// sums the rows of a group.
func withKey(r models.CostUsage, name string) models.CostUsage {
	r.CostKey = uuid.NewSHA1(uuid.Nil, []byte(name))
	return r
}

// Several rows fall into one group: the totals are summed, not collapsed to one row, and the
// unpriced counters are summed too.
func TestCostService_TwoRowsOfTheSameGroupAreSummed(t *testing.T) {
	base := costUsageRow("2026-11", str("customer-support"), str("refund-agent"), str("support-key"), str("alice@wso2.com"), "openai", str("gpt-4o"), "10.50", 2, 1)
	other := withKey(base, "3f2b8c1e-9d4a-4e0b-8a57-6c1d2e3f4a5b")
	other.Cost, other.MissingPriceRequests, other.UsageUnavailableRequests = "4.25", 1, 3
	base = withKey(base, "9a1c7d20-55e4-4b0f-b3c1-0d6e8f2a7b41")
	s, _ := newCostFixture(t, []models.CostUsage{base, other})

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "agent", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1, "one agent group, whatever the keys")
	g := report.CostByGroup[0]
	assert.Equal(t, "refund-agent", g.GetId())
	assert.Equal(t, "customer-support", g.GetProject())
	assert.Equal(t, "14.75", g.Cost)
	assert.Equal(t, spec.UnpricedRequests{MissingPrice: 3, UsageUnavailable: 4}, g.UnpricedRequests)
	assert.Equal(t, "14.75", g.Monthly[2].Cost)
}

// Several rows over several months: each month and the total are sums over the rows, groups
// sort by the summed total, and rows out of the window are ignored.
func TestCostService_RowsAcrossMonths(t *testing.T) {
	row := func(month, provider, source, cost string) models.CostUsage {
		r := costUsageRow(month, nil, nil, nil, nil, provider, nil, cost, 0, 0)
		r.CostKey = uuid.MustParse("11111111-1111-4111-8111-" + map[string]string{"openai": "111111111111", "anthropic": "222222222222"}[provider])
		r = withKey(r, month+provider+source)
		return r
	}
	s, _ := newCostFixture(t, []models.CostUsage{
		row("2026-09", "openai", "a", "1.00"), row("2026-10", "openai", "b", "2.00"), row("2026-11", "openai", "c", "3.00"),
		row("2026-11", "openai", "a", "0.50"), row("2026-11", "anthropic", "a", "5.00"), row("2026-11", "anthropic", "b", "5.00"),
		row("2026-06", "openai", "a", "999.00"),
	})

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "llmProvider", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 2)
	assert.Equal(t, "anthropic", report.CostByGroup[0].GetId(), "10.00 beats 6.50")
	assert.Equal(t, "10.00", report.CostByGroup[0].Cost)
	openai := report.CostByGroup[1]
	assert.Equal(t, "6.50", openai.Cost)
	assert.Equal(t, []spec.MonthlyCost{{Month: "2026-09", Cost: "1.00"}, {Month: "2026-10", Cost: "2.00"}, {Month: "2026-11", Cost: "3.50"}}, openai.Monthly)
}

// Two rows of a group add up, counters included.
func TestCostService_TwoRowsAddUpWithCounters(t *testing.T) {
	legacy := costUsageRow("2026-11", nil, nil, nil, nil, "openai", nil, "8.00", 1, 0)
	real := withKey(legacy, "3f2b8c1e-9d4a-4e0b-8a57-6c1d2e3f4a5b")
	real.Cost, real.MissingPriceRequests = "2.00", 2
	s, _ := newCostFixture(t, []models.CostUsage{legacy, real})

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Equal(t, "10.00", report.CostByGroup[0].Cost, "rows add up")
	assert.EqualValues(t, 3, report.CostByGroup[0].UnpricedRequests.MissingPrice)
}

// Requests without a value stay one group with a null id across rows.
func TestCostService_NullGroupSumsAcrossRows(t *testing.T) {
	a := withKey(costUsageRow("2026-11", nil, nil, nil, nil, "openai", nil, "1.25", 0, 0), "a")
	b := withKey(costUsageRow("2026-11", nil, nil, nil, nil, "openai", nil, "2.50", 0, 0), "b")
	s, _ := newCostFixture(t, []models.CostUsage{a, b})

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "agent", nil)

	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Nil(t, report.CostByGroup[0].Id.Get())
	assert.Equal(t, "3.75", report.CostByGroup[0].Cost)
}

func TestCostService_EnvironmentIsAGroupAndAFilterType(t *testing.T) {
	prod := costUsageRow("2026-11", str("online-shop"), str("returns-bot"), nil, nil, "openai", nil, "2.50", 0, 0)
	prod.Dimensions[models.CostDimEnvironment] = "production"
	staging := costUsageRow("2026-11", str("online-shop"), str("returns-bot"), nil, nil, "openai", nil, "0.50", 0, 0)
	staging.Dimensions[models.CostDimEnvironment] = "staging"
	untagged := costUsageRow("2026-11", nil, nil, nil, nil, "openai", nil, "1.00", 0, 0)
	s, _ := newCostFixture(t, []models.CostUsage{prod, staging, untagged})

	report, err := s.Costs(context.Background(), "ou-wso2", "wso2", "environment", nil)
	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 3)
	assert.Equal(t, "production", report.CostByGroup[0].GetId())
	assert.Equal(t, "2.50", report.CostByGroup[0].Cost)
	assert.False(t, report.CostByGroup[1].GetId() != "", "traffic with no environment is one group with a null id")
	assert.Equal(t, "1.00", report.CostByGroup[1].Cost)
	assert.Equal(t, "staging", report.CostByGroup[2].GetId())

	report, err = s.Costs(context.Background(), "ou-wso2", "wso2", "", []string{"environment:staging"})
	require.NoError(t, err)
	require.Len(t, report.CostByGroup, 1)
	assert.Equal(t, "0.50", report.CostByGroup[0].Cost)
}
