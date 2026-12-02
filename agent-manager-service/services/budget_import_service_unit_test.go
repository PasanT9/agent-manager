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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/audit"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

const importHeader = "name,displayName,description,amount,period,action,blockAt,splitBy,splitByExpression," +
	"llmProvider,project,agent,apiKey,attributes,exemptions,thresholds,channels,labels\n"

func (f *budgetFixture) importCSV(t *testing.T, csv string, opts BudgetImportOptions) (*spec.BudgetImportResult, error) {
	t.Helper()
	return f.svc.Import(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", strings.NewReader(csv), opts)
}

// rowErrors lists "row:column:code" of every error in the result.
func rowErrors(r *spec.BudgetImportResult) []string {
	var out []string
	for _, row := range r.Results {
		for _, e := range row.Errors {
			column := ""
			if e.Column != nil {
				column = *e.Column
			}
			out = append(out, fmt.Sprintf("%d:%s:%s", row.Row, column, e.Code))
		}
	}
	return out
}

func TestBudgetImport_CreatesEveryRowAndTellsGateways(t *testing.T) {
	f := newBudgetFixture(t)
	rec := &recordingAuditor{}
	csv := "\xEF\xBB\xBF" + importHeader +
		`org-monthly-ceiling,Organization monthly ceiling,All LLM spend,5000.00,month,block,95,,,,,,,,,80;100,platform-slack,finance` + "\n" +
		`online-shop-each-agent,,,50.00,week,allow,,agent,,openai;anthropic,online-shop,,ci-key,"[""request.auth.claims.tier == \""pro\""""]",` +
		`"[{""type"":""project"",""id"":""api-platform""}]",,,shop;agents` + "\n"

	got, err := f.svc.Import(auditCtx(rec), budgetOU, budgetOrg, "admin-1", strings.NewReader(csv), BudgetImportOptions{})

	require.NoError(t, err)
	assert.True(t, got.Applied)
	assert.Equal(t, spec.BudgetImportSummary{Valid: 2, Created: 2}, got.Summary)
	assert.Equal(t, []string{"created:org-monthly-ceiling", "created:online-shop-each-agent"}, f.notifier.saved)
	assert.Equal(t, []audit.Action{audit.ActionBudgetImport}, rec.actions())

	ceiling := f.budgets["org-monthly-ceiling"].Configuration
	assert.Equal(t, "Organization monthly ceiling", ceiling.DisplayName)
	assert.Equal(t, int32(95), *ceiling.Limit.BlockAt)
	assert.Equal(t, []int32{80, 100}, ceiling.Warnings.Thresholds)
	assert.Equal(t, []string{"finance"}, ceiling.Labels)
	assert.Equal(t, "admin-1", f.budgets["org-monthly-ceiling"].CreatedBy)

	each := f.budgets["online-shop-each-agent"].Configuration
	assert.Equal(t, "online-shop-each-agent", each.DisplayName, "a blank display name is the name")
	require.Len(t, each.Filters, 5, "one filter per value, then the attribute filters")
	assert.Equal(t, "llmProvider", each.Filters[0].Type)
	assert.Equal(t, "anthropic", *each.Filters[1].ID)
	assert.Equal(t, "project", each.Filters[2].Type)
	assert.Equal(t, "apiKey", each.Filters[3].Type)
	assert.Equal(t, "attribute", each.Filters[4].Type)
	assert.Equal(t, "agent", each.Limit.SplitBy.Type)
	require.Len(t, each.Exemptions, 1)
}

func TestBudgetImport_StarIsTheAnyValueFilter(t *testing.T) {
	f := newBudgetFixture(t)
	csv := importHeader + `every-project,,,10.00,day,block,,project,,,*,,,,,,,` + "\n" +
		`every-agent,,,10.00,day,block,,,,,,*,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.True(t, got.Applied, "%v", rowErrors(got))
	for _, name := range []string{"every-project", "every-agent"} {
		require.Len(t, f.budgets[name].Configuration.Filters, 1)
		assert.Nil(t, f.budgets[name].Configuration.Filters[0].ID, "the filter without an id matches any value")
	}
}

func TestBudgetImport_DryRunChecksAndSavesNothing(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.CreateManyForControlPlaneFunc = nil // would panic
	csv := importHeader + `shop-limit,,,20.00,month,block,,,,openai,,,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{DryRun: true})

	require.NoError(t, err)
	assert.True(t, got.DryRun)
	assert.False(t, got.Applied)
	assert.Equal(t, int32(1), got.Summary.Valid)
	assert.Equal(t, "create", *got.Results[0].Action)
	assert.Empty(t, f.notifier.saved)
}

func TestBudgetImport_ListsEveryBadCellAndSavesNothing(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.CreateManyForControlPlaneFunc = nil // would panic
	csv := importHeader +
		`good-one,,,20.00,month,block,,,,openai,,,,,,,,` + "\n" +
		`Bad Name,,,-1,decade,stop,150,teams,,,,,,,,0;2000,,` + "\n" +
		`good-two,,,20.00,month,block,,,,openai,,,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, spec.BudgetImportSummary{Valid: 2, Error: 1, Created: 2}, got.Summary)
	assert.Equal(t, []string{
		"3:name:VALIDATION_ERROR", "3:amount:VALIDATION_ERROR", "3:period:VALIDATION_ERROR", "3:action:VALIDATION_ERROR",
		"3:splitBy:VALIDATION_ERROR", "3:blockAt:VALIDATION_ERROR", "3:thresholds:VALIDATION_ERROR",
	}, rowErrors(got), "rows count from the header as 1; every bad cell of the row is listed")
	assert.Empty(t, f.notifier.saved)
}

func TestBudgetImport_CrossFieldAndReferenceErrorsPointAtTheirColumn(t *testing.T) {
	tests := []struct {
		name string
		row  string
		want []string
	}{
		{"unknown provider", `r,,,10.00,month,block,,,,mistral,,,,,,,,`, []string{"2:llmProvider:REFERENCE_NOT_FOUND"}},
		{"unknown project", `r,,,10.00,month,block,,,,,payments,,,,,,,`, []string{"2:project:REFERENCE_NOT_FOUND"}},
		{"unknown agent", `r,,,10.00,month,block,,,,,,online-shop/refunds-bot,,,,,,`, []string{"2:agent:REFERENCE_NOT_FOUND"}},
		{"unknown api key", `r,,,10.00,month,block,,,,,,,nope,,,,,`, []string{"2:apiKey:REFERENCE_NOT_FOUND"}},
		{"unknown channel", `r,,,10.00,month,block,,,,,,,,,,80,finance-webhook,`, []string{"2:channels:CHANNEL_NOT_AVAILABLE"}},
		{"agent without its project", `r,,,10.00,month,block,,,,,,returns-bot,,,,,,`, []string{"2:agent:VALIDATION_ERROR"}},
		{"star with other values", `r,,,10.00,month,block,,,,,*;online-shop,,,,,,,`, []string{"2:project:VALIDATION_ERROR"}},
		{"a value twice", `r,,,10.00,month,block,,,,openai;openai,,,,,,,,`, []string{"2:llmProvider:VALIDATION_ERROR"}},
		{"attributes not JSON", `r,,,10.00,month,block,,,,,,,,not-json,,,,`, []string{"2:attributes:VALIDATION_ERROR"}},
		{"attribute expression too costly or invalid", `r,,,10.00,month,block,,,,,,,,"[""request.auth.claims.x =="" ]",,,,`, []string{"2:attributes:INVALID_EXPRESSION"}},
		{"exemption with an unknown field", `r,,,10.00,month,block,,,,,,,,,"[{""type"":""project"",""id"":""api-platform"",""reason"":""x""}]",,,`, []string{"2:exemptions:VALIDATION_ERROR"}},
		{"split by the type of a one-value filter", `r,,,10.00,month,block,,project,,,api-platform,,,,,,,`, []string{"2:splitBy:VALIDATION_ERROR"}},
		{"a label with a space", `r,,,10.00,month,block,,,,,,,,,,,,cost centre`, []string{"2:labels:VALIDATION_ERROR"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newBudgetFixture(t)

			got, err := f.importCSV(t, importHeader+tt.row+"\n", BudgetImportOptions{})

			require.NoError(t, err)
			assert.False(t, got.Applied)
			assert.Equal(t, tt.want, rowErrors(got))
		})
	}
}

// Channels are checked per row against the row's projects, and an error names the channels column.
func TestBudgetImport_ChannelsAreCheckedAgainstTheRowsProjects(t *testing.T) {
	f := channelFixture(t)
	csv := importHeader +
		`org-ok,,,10.00,month,block,,,,,,,,,,80,finance-slack;platform-oncall,` + "\n" +
		`org-bad,,,10.00,month,block,,,,,,,,,,80,shop-only,` + "\n" +
		`shop-ok,,,10.00,month,block,,,,,online-shop,,,,,80,shop-only,` + "\n" +
		`two-bad,,,10.00,month,block,,,,,online-shop;payments,,,,,80,shop-only,` + "\n" +
		`two-ok,,,10.00,month,block,,,,,online-shop;payments,,,,,80,two-projects,` + "\n" +
		`agent-ok,,,10.00,month,block,,,,,,online-shop/returns-bot,,,,80,shop-only,` + "\n" +
		`gone,,,10.00,month,block,,,,,online-shop,,,,,80,finance-webhook,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"3:channels:CHANNEL_NOT_AVAILABLE", "5:channels:CHANNEL_NOT_AVAILABLE", "8:channels:CHANNEL_NOT_AVAILABLE"}, rowErrors(got))
	for _, row := range got.Results {
		for _, e := range row.Errors {
			switch row.Row {
			case 3, 5:
				assert.Equal(t, "Notification channel is not available", e.Message)
			case 8:
				assert.Equal(t, "Notification channel not found", e.Message)
			}
		}
	}
}

// An import checks API keys in the apiKey column and in the exemptions, row by row.
func TestBudgetImport_APIKeysMustExist(t *testing.T) {
	f := newBudgetFixture(t)
	csv := importHeader +
		`key-ok,,,10.00,month,block,,,,,,,ci-key,,"[{""type"":""apiKey"",""id"":""ci-key""}]",,,` + "\n" +
		`key-filter,,,10.00,month,block,,,,,,,nope,,,,,` + "\n" +
		`key-exempt,,,10.00,month,block,,,,,,,,,"[{""type"":""apiKey"",""id"":""nope""}]",,,` + "\n" +
		`key-split,,,10.00,month,block,,apiKey,,,,,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"3:apiKey:REFERENCE_NOT_FOUND", "4:exemptions:REFERENCE_NOT_FOUND"}, rowErrors(got))
}

// An import can give each environment its own limit (splitBy environment), alone or among filters.
func TestBudgetImport_SplitByEnvironment(t *testing.T) {
	f := newBudgetFixture(t)
	header := "name,displayName,description,amount,period,action,blockAt,splitBy,splitByExpression," +
		"llmProvider,project,agent,apiKey,environment,attributes,exemptions,thresholds,channels,labels\n"
	csv := header +
		`env-split,,,10.00,month,block,,environment,,,,,,,,,,,` + "\n" +
		`env-split-in-project,,,10.00,month,block,,environment,,,api-platform,,,,,,,,` + "\n" +
		`env-split-of-one,,,10.00,month,block,,environment,,,,,,production,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"4:splitBy:VALIDATION_ERROR"}, rowErrors(got), "only a split of one named environment is refused")
}

func TestBudgetImport_DuplicateNameInTheFile(t *testing.T) {
	f := newBudgetFixture(t)
	csv := importHeader +
		`shop-limit,,,20.00,month,block,,,,openai,,,,,,,,` + "\n" +
		`shop-limit,,,30.00,month,block,,,,openai,,,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.Equal(t, []string{"3:name:BUDGET_ALREADY_EXISTS"}, rowErrors(got), "the later row fails")
	assert.False(t, got.Applied)
}

func TestBudgetImport_FileProblems(t *testing.T) {
	tests := []struct {
		name      string
		csv       string
		wantField string // the header column a header problem is about
	}{
		{"empty file", "", ""},
		{"no rows", importHeader, ""},
		{"unknown column", "name,amount,period,action,colour\nx,1.00,day,block,red\n", "colour"},
		{"repeated column", "name,name,amount,period,action\nx,x,1.00,day,block\n", "name"},
		{"missing required column", "name,amount,period\nx,1.00,day\n", "action"},
		{"not CSV", "name,amount,period,action\n\"x,1.00,day,block\n", ""},
		{"too many rows", "name,amount,period,action\n" + strings.Repeat("x,1.00,day,block\n", 501), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newBudgetFixture(t)

			got, err := f.importCSV(t, tt.csv, BudgetImportOptions{})

			assert.Nil(t, got)
			var be *BudgetError
			require.ErrorAs(t, err, &be)
			assert.Equal(t, utils.ErrCodeInvalidCSV, be.Code)
			assert.Equal(t, "CSV file is invalid", be.Message)
			assert.Equal(t, tt.wantField, be.Field)
			assert.ErrorIs(t, err, utils.ErrInvalidCSV)
		})
	}

	t.Run("500 rows are the most", func(t *testing.T) {
		f := newBudgetFixture(t)
		var sb strings.Builder
		sb.WriteString("name,amount,period,action\n")
		for i := 0; i < 500; i++ {
			fmt.Fprintf(&sb, "budget-%d,1.00,day,allow\n", i)
		}

		got, err := f.importCSV(t, sb.String(), BudgetImportOptions{})

		require.NoError(t, err)
		assert.True(t, got.Applied)
		assert.Len(t, f.budgets, 500)
	})

	t.Run("onExisting must be known", func(t *testing.T) {
		f := newBudgetFixture(t)

		_, err := f.importCSV(t, importHeader, BudgetImportOptions{OnExisting: "overwrite"})

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, "onExisting", be.Field)
	})
}

func TestBudgetImport_OnExisting(t *testing.T) {
	existing := func(f *budgetFixture, t *testing.T) *models.Budget {
		return f.seed(t, func(r *budgetRequest) {
			r.Name, r.Status = "shop-limit", ptr("inactive")
			r.Limit = spec.BudgetLimit{Amount: "20.00", Period: "month", Action: "block"}
			r.Filters = []spec.BudgetFilter{{Type: "llmProvider", Id: ptr("openai")}}
			r.Warnings = nil
		})
	}
	row := `shop-limit,Shop limit,,75.00,month,allow,,,,openai,,,,,,,,` + "\n"

	t.Run("fail is the default and names the way out", func(t *testing.T) {
		f := newBudgetFixture(t)
		existing(f, t)

		got, err := f.importCSV(t, importHeader+row, BudgetImportOptions{})

		require.NoError(t, err)
		assert.Equal(t, []string{"2:name:BUDGET_ALREADY_EXISTS"}, rowErrors(got))
		assert.Equal(t, "Budget already exists", got.Results[0].Errors[0].Message)
		assert.False(t, got.Applied)
	})

	t.Run("skip leaves it alone", func(t *testing.T) {
		f := newBudgetFixture(t)
		existing(f, t)

		got, err := f.importCSV(t, importHeader+row, BudgetImportOptions{OnExisting: "skip"})

		require.NoError(t, err)
		assert.True(t, got.Applied)
		assert.Equal(t, int32(1), got.Summary.Skipped)
		assert.Equal(t, "20.00", f.budgets["shop-limit"].Configuration.Limit.Amount)
		assert.Empty(t, f.notifier.saved)
	})

	t.Run("update replaces the editable fields and keeps the status", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := existing(f, t)

		got, err := f.importCSV(t, importHeader+row, BudgetImportOptions{OnExisting: "update"})

		require.NoError(t, err)
		assert.True(t, got.Applied, "%v", rowErrors(got))
		assert.Equal(t, int32(1), got.Summary.Updated)
		stored := f.budgets["shop-limit"]
		assert.Equal(t, b.ID, stored.ID)
		assert.Equal(t, "75.00", stored.Configuration.Limit.Amount)
		assert.Equal(t, "allow", stored.Configuration.Limit.Action)
		assert.Equal(t, "Shop limit", stored.Configuration.DisplayName)
		assert.Equal(t, "inactive", stored.Configuration.Status, "status is not a CSV column and stays")
		assert.Equal(t, []string{"updated:shop-limit"}, f.notifier.saved)
	})

	t.Run("update refuses a changed period, split or filters", func(t *testing.T) {
		tests := map[string]struct {
			row  string
			want string
		}{
			"period":  {`shop-limit,,,75.00,week,block,,,,openai,,,,,,,,`, "2:period:VALIDATION_ERROR"},
			"split":   {`shop-limit,,,75.00,month,block,,agent,,openai,,,,,,,,`, "2:splitBy:VALIDATION_ERROR"},
			"filters": {`shop-limit,,,75.00,month,block,,,,anthropic,,,,,,,,`, "2::VALIDATION_ERROR"},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				f := newBudgetFixture(t)
				existing(f, t)

				got, err := f.importCSV(t, importHeader+tt.row+"\n", BudgetImportOptions{OnExisting: "update"})

				require.NoError(t, err)
				assert.Equal(t, []string{tt.want}, rowErrors(got))
				assert.Equal(t, "20.00", f.budgets["shop-limit"].Configuration.Limit.Amount)
			})
		}
	})

	t.Run("update refuses a gateway's budget", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := existing(f, t)
		b.Origin = models.BudgetOriginGateway

		got, err := f.importCSV(t, importHeader+row, BudgetImportOptions{OnExisting: "update"})

		require.NoError(t, err)
		assert.Equal(t, []string{"2:name:BUDGET_READ_ONLY"}, rowErrors(got))
	})

	t.Run("a name held by another kind of resource fails the row", func(t *testing.T) {
		f := newBudgetFixture(t)
		f.repo.TakenNamesFunc = func(context.Context, string, []string) ([]string, error) { return []string{"shop-limit"}, nil }

		got, err := f.importCSV(t, importHeader+row, BudgetImportOptions{OnExisting: "update"})

		require.NoError(t, err)
		assert.Equal(t, []string{"2:name:BUDGET_ALREADY_EXISTS"}, rowErrors(got))
	})
}

func TestBudgetImport_ANameTakenAtCommitSavesNothing(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.CreateManyForControlPlaneFunc = func(context.Context, []*models.Budget, []*models.Budget) error {
		return fmt.Errorf("creating: %w", &repositories.BudgetNameTakenError{Name: "second"})
	}
	csv := importHeader +
		`first,,,20.00,month,block,,,,openai,,,,,,,,` + "\n" +
		`second,,,20.00,month,block,,,,openai,,,,,,,,` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"3:name:BUDGET_ALREADY_EXISTS"}, rowErrors(got))
	assert.Empty(t, f.notifier.saved)
}

func TestBudgetImport_AStorageFailureIsNotARowError(t *testing.T) {
	f := newBudgetFixture(t)
	boom := fmt.Errorf("connection reset")
	f.repo.CreateManyForControlPlaneFunc = func(context.Context, []*models.Budget, []*models.Budget) error { return boom }

	_, err := f.importCSV(t, importHeader+`first,,,20.00,month,block,,,,openai,,,,,,,,`+"\n", BudgetImportOptions{})

	require.ErrorIs(t, err, boom)
}

func TestBudgetImport_LooksEachReferenceUpOnce(t *testing.T) {
	f := newBudgetFixture(t)
	projectLookups := 0
	original := f.oc.GetProjectFunc
	f.oc.GetProjectFunc = func(ctx context.Context, ou, name string) (*models.ProjectResponse, error) {
		projectLookups++
		return original(ctx, ou, name)
	}
	var sb strings.Builder
	sb.WriteString(importHeader)
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "shop-%d,,,10.00,month,block,,,,,online-shop,,,,,,,\n", i)
	}

	got, err := f.importCSV(t, sb.String(), BudgetImportOptions{})

	require.NoError(t, err)
	assert.True(t, got.Applied)
	assert.Equal(t, 1, projectLookups, "50 rows naming one project ask OpenChoreo once")
}

func TestBudgetImport_NULInACellIsARowErrorNotAFailure(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.CreateManyForControlPlaneFunc = nil // would panic
	csv := importHeader +
		"good-one,,,20.00,month,block,,,,openai,,,,,,,,\n" +
		"bad-one,Platform\x00team,,20.00,month,block,,,,openai,,,,,,,,\n" +
		"bad-two,,desc\x00,20.00,month,block,,,,openai,,,,,,,platform\x00slack,\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"3:displayName:VALIDATION_ERROR", "4:description:VALIDATION_ERROR", "4:channels:VALIDATION_ERROR"}, rowErrors(got))
}

// environment is a CSV column after apiKey: a filter by the environment's handle, which must exist.
func TestBudgetImport_EnvironmentColumn(t *testing.T) {
	const header = "name,amount,period,action,llmProvider,project,agent,apiKey,environment,exemptions\n"
	f := newBudgetFixture(t)
	csv := header +
		`prod-only,10.00,month,block,,,,,production,` + "\n" +
		`two-envs,10.00,month,block,,,,,production;staging,"[{""type"":""environment"",""id"":""staging""}]"` + "\n" +
		`no-such-env,10.00,month,block,,,,,qa,` + "\n" +
		`star-is-no-environment,10.00,month,block,,,,,*,` + "\n" +
		`env-exempt,10.00,month,block,,,,,,"[{""type"":""environment"",""id"":""qa""}]"` + "\n"

	got, err := f.importCSV(t, csv, BudgetImportOptions{DryRun: true})

	require.NoError(t, err)
	assert.False(t, got.Applied)
	assert.Equal(t, []string{"4:environment:REFERENCE_NOT_FOUND", "5:environment:REFERENCE_NOT_FOUND", "6:exemptions:REFERENCE_NOT_FOUND"}, rowErrors(got))

	got, err = f.importCSV(t, header+
		`prod-only,10.00,month,block,,,,,production,`+"\n"+
		`two-envs,10.00,month,block,,,,,production;staging,"[{""type"":""environment"",""id"":""staging""}]"`+"\n", BudgetImportOptions{})
	require.NoError(t, err)
	require.True(t, got.Applied, "%v", rowErrors(got))
	filters := f.budgets["two-envs"].Configuration.Filters
	require.Len(t, filters, 2)
	assert.Equal(t, models.BudgetTypeEnvironment, filters[0].Type)
	assert.Equal(t, "production", *filters[0].ID)
	assert.Equal(t, "staging", *filters[1].ID)
}
