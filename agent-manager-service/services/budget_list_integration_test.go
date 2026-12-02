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

package services

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/db"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
)

// The budget list over the real database: what each query parameter matches, the order, and the pages.
func TestBudgetList_OnTheDatabase(t *testing.T) {
	gdb := db.GetDB()
	ctx := context.Background()
	repo := repositories.NewBudgetRepository(gdb)
	usage := repositories.NewBudgetUsageRepository(gdb)
	ouID, otherOU := "ou-"+uuid.NewString()[:8], "ou-"+uuid.NewString()[:8]
	t.Cleanup(func() { gdb.Exec(`DELETE FROM budgets WHERE ou_id IN (?, ?)`, ouID, otherOU) })

	add := func(org, name, displayName string, mutate func(c *models.BudgetConfig)) *models.Budget {
		t.Helper()
		b := &models.Budget{
			OUID: org, Name: name, Origin: models.BudgetOriginControlPlane,
			Configuration: models.BudgetConfig{
				DisplayName: displayName, Status: models.BudgetStatusActive,
				Limit:   models.BudgetLimit{Amount: "100.00", Period: models.BudgetPeriodMonth, Action: models.BudgetActionBlock},
				Filters: []models.BudgetFilter{}, Exemptions: []models.BudgetExemption{},
			},
		}
		if mutate != nil {
			mutate(&b.Configuration)
		}
		require.NoError(t, repo.CreateForControlPlane(ctx, b))
		return b
	}
	openai := add(ouID, "api-platform-openai", "API Platform on OpenAI", func(c *models.BudgetConfig) {
		c.Labels = []string{"finance", "ai"}
		c.Filters = []models.BudgetFilter{
			{Type: models.BudgetTypeProject, ID: strPtr("api-platform")},
			{Type: models.BudgetTypeLLMProvider, ID: strPtr("openai")},
		}
	})
	add(ouID, "shop-agent", "online shop returns bot", func(c *models.BudgetConfig) {
		c.Labels, c.Status = []string{"shop"}, models.BudgetStatusInactive
		c.Filters = []models.BudgetFilter{{Type: models.BudgetTypeAgent, ID: strPtr("returns-bot"), Project: strPtr("online-shop")}}
	})
	add(ouID, "shop-project", "Online shop", func(c *models.BudgetConfig) {
		c.Filters = []models.BudgetFilter{{Type: models.BudgetTypeProject, ID: strPtr("online-shop")}}
		c.Exemptions = []models.BudgetExemption{{Type: models.BudgetTypeAPIKey, ID: strPtr("ci-key")}}
	})
	add(ouID, "org-ceiling", "Organization ceiling", nil)
	add(ouID, "odd-name", "100% of a_b!", func(c *models.BudgetConfig) {
		c.Filters = []models.BudgetFilter{{Type: models.BudgetTypeEnvironment, ID: strPtr("production")}}
	})
	add(otherOU, "elsewhere", "Online shop", func(c *models.BudgetConfig) {
		c.Labels = []string{"finance", "ai", "shop"}
		c.Filters = []models.BudgetFilter{{Type: models.BudgetTypeProject, ID: strPtr("online-shop")}}
	})

	svc := NewBudgetService(repo, usage, nil, nil, nil, nil, nil).(*budgetService)
	now := time.Date(2026, time.June, 3, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	list := func(t *testing.T, q BudgetListQuery) *spec.BudgetListResponse {
		t.Helper()
		got, err := svc.List(ctx, ouID, "wso2", q)
		require.NoError(t, err)
		return got
	}
	names := func(t *testing.T, q BudgetListQuery) []string {
		t.Helper()
		out := []string{}
		for _, b := range list(t, q).Budgets {
			out = append(out, b.Metadata.Name)
		}
		return out
	}

	t.Run("this organization's budgets, by display name ignoring case", func(t *testing.T) {
		got := list(t, BudgetListQuery{})
		assert.Equal(t, []string{"odd-name", "api-platform-openai", "shop-project", "shop-agent", "org-ceiling"}, names(t, BudgetListQuery{}))
		assert.Equal(t, int32(5), got.Total)
		assert.Equal(t, int32(20), got.Limit)
		assert.Equal(t, "API Platform on OpenAI", *got.Budgets[1].Spec.DisplayName)
	})
	t.Run("filter", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			filters []string
			want    []string
		}{
			{"project, also by its agent filters", []string{"project:online-shop"}, []string{"shop-project", "shop-agent"}},
			{"agent counts its project's budgets", []string{"agent:online-shop/returns-bot"}, []string{"shop-project", "shop-agent"}},
			{"another agent of the project", []string{"agent:online-shop/other-bot"}, []string{"shop-project"}},
			{"agent by its id alone", []string{"agent:returns-bot"}, []string{"shop-agent"}},
			{"llm provider", []string{"llmProvider:openai"}, []string{"api-platform-openai"}},
			{"environment", []string{"environment:production"}, []string{"odd-name"}},
			{"an exemption names it too", []string{"apiKey:ci-key"}, []string{"shop-project"}},
			{"all must match", []string{"project:online-shop", "apiKey:ci-key"}, []string{"shop-project"}},
			{"with an agent filter too", []string{"agent:online-shop/returns-bot", "apiKey:ci-key"}, []string{"shop-project"}},
			{"the id is not a pattern", []string{"llmProvider:open%"}, []string{}},
			{"quotes are text", []string{`llmProvider:x"}]`}, []string{}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				assert.Equal(t, tt.want, names(t, BudgetListQuery{Filters: tt.filters}))
			})
		}
	})
	t.Run("search in the name, display name and labels, ignoring case", func(t *testing.T) {
		assert.Equal(t, []string{"org-ceiling"}, names(t, BudgetListQuery{Search: "  CEILING "}))
		assert.Equal(t, []string{"api-platform-openai"}, names(t, BudgetListQuery{Search: "Financ"}))
		assert.Equal(t, []string{"shop-project", "shop-agent"}, names(t, BudgetListQuery{Search: "online shop"}))
		assert.Equal(t, []string{"shop-project", "shop-agent"}, names(t, BudgetListQuery{Search: "shop-"}))
		for _, literal := range []string{"%", "_", "!", "0% of a_b!"} {
			assert.Equal(t, []string{"odd-name"}, names(t, BudgetListQuery{Search: literal}), "%q is text, not a pattern", literal)
		}
		assert.Empty(t, names(t, BudgetListQuery{Search: "openai-provider"}), "filters are not searched")
	})
	t.Run("labels must all be present, exactly", func(t *testing.T) {
		assert.Equal(t, []string{"api-platform-openai"}, names(t, BudgetListQuery{Labels: []string{"finance", "ai"}}))
		assert.Empty(t, names(t, BudgetListQuery{Labels: []string{"finance", "shop"}}))
		assert.Empty(t, names(t, BudgetListQuery{Labels: []string{"Finance"}}))
	})
	t.Run("status", func(t *testing.T) {
		assert.Equal(t, []string{"shop-agent"}, names(t, BudgetListQuery{Status: "inactive"}))
		assert.Len(t, names(t, BudgetListQuery{Status: "active"}), 4)
	})
	t.Run("parameters combine", func(t *testing.T) {
		assert.Equal(t, []string{"shop-agent"},
			names(t, BudgetListQuery{Filters: []string{"project:online-shop"}, Status: "inactive", Search: "bot", Labels: []string{"shop"}}))
	})
	t.Run("text no budget can hold matches nothing, and is not a failure", func(t *testing.T) {
		for _, q := range []BudgetListQuery{
			{Search: "a\x00b"}, {Labels: []string{"a\x00b"}}, {Filters: []string{"project:a\x00b"}},
			{Filters: []string{"agent:online-shop/a\x00b", "apiKey:\xff"}}, {Search: "\xff\xfe"},
		} {
			got := list(t, q)
			assert.Empty(t, got.Budgets, "%q", q)
			assert.Zero(t, got.Total, "%q", q)
		}
	})
	t.Run("pages after sorting, with the total of every match", func(t *testing.T) {
		got := list(t, BudgetListQuery{Limit: 2, Offset: 1})
		assert.Equal(t, []string{"api-platform-openai", "shop-project"}, names(t, BudgetListQuery{Limit: 2, Offset: 1}))
		assert.Equal(t, int32(5), got.Total)
		past := list(t, BudgetListQuery{Limit: 2, Offset: 10})
		assert.Empty(t, past.Budgets)
		assert.Equal(t, int32(5), past.Total)
		byAgent := list(t, BudgetListQuery{Filters: []string{"agent:online-shop/returns-bot"}, Limit: 1, Offset: 1})
		assert.Equal(t, int32(2), byAgent.Total)
		require.Len(t, byAgent.Budgets, 1)
		assert.Equal(t, "shop-agent", byAgent.Budgets[0].Metadata.Name)
	})
	t.Run("limitReached, with other parameters and pages", func(t *testing.T) {
		require.NoError(t, usage.Record(ctx, []models.BudgetUsage{{
			BudgetID: openai.ID, BudgetUsageID: uuid.New(), OUID: ouID, Usage: map[string]string{},
			PeriodStart: time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), Spent: "100.00", UpdatedAt: now,
		}}, nil))
		got := list(t, BudgetListQuery{Status: "limitReached"})
		assert.Equal(t, int32(1), got.Total)
		assert.Equal(t, []string{"api-platform-openai"}, names(t, BudgetListQuery{Status: "limitReached", Search: "openai"}))
		assert.Empty(t, names(t, BudgetListQuery{Status: "limitReached", Labels: []string{"shop"}}))
		assert.Empty(t, names(t, BudgetListQuery{Status: "limitReached", Offset: 1}))
	})
}
