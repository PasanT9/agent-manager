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
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// apiWording matches what a message must not say: a field path ("limit.amount", "filters[0]",
// "spec.") or a term of the API ("splitBy", "blockAt"). "CEL" may only be named as the "CEL
// expression" the form itself asks for. The message is for a person; the exact field is the
// error's Field, which reaches the client as additionalData.field.
var apiWording = regexp.MustCompile(
	`\b(?:spec\.)?(?:limit|filters|exemptions|warnings|metadata)(?:\.[a-z]|\[\d)` +
		`|\bspec\.|\bCEL\b(?:[^ ]| [^e]|$)|\bsplitBy\b|\bgroupBy\b|\bapiVersion\b|\bblockAt\b|\bllmProvider\b|\bapiKey\b`)

// assertGenericMessage checks a message follows the convention: short and fixed, with no value,
// quote, field path or API term and no full stop, like the platform's "Invalid input". Where the
// problem is belongs to the error's field, not to the message.
func assertGenericMessage(t *testing.T, message, label string) {
	t.Helper()
	assert.NotEmpty(t, message, label)
	assert.LessOrEqual(t, len(message), 45, "%s: %q is too long to be generic", label, message)
	assert.NotRegexp(t, apiWording, message, "%s: %q is written for the API", label, message)
	assert.NotRegexp(t, `[0-9"'`+"`"+`]`, message, "%s: %q carries a value or a quote", label, message)
	assert.False(t, strings.HasSuffix(message, "."), "%s: %q ends in a full stop", label, message)
}

func assertGeneric(t *testing.T, e *BudgetError, label string) {
	t.Helper()
	require.NotNil(t, e, label)
	assertGenericMessage(t, e.Message, label)
}

// invalidRequests is a table of budgets that each break one rule, reaching every branch of the
// validator that has a message.
func invalidRequests() map[string]func(*budgetRequest) {
	attribute := func(expression string) spec.BudgetFilter {
		return spec.BudgetFilter{Type: "attribute", Expression: ptr(expression)}
	}
	return map[string]func(*budgetRequest){
		"bad name":                   func(r *budgetRequest) { r.Name = "Not Valid" },
		"long display name":          func(r *budgetRequest) { r.DisplayName = ptr(strings.Repeat("a", 500)) },
		"long description":           func(r *budgetRequest) { r.Description = ptr(strings.Repeat("a", 5000)) },
		"bad status":                 func(r *budgetRequest) { r.Status = ptr("paused") },
		"too many labels":            func(r *budgetRequest) { r.Labels = strings.Split(strings.Repeat("l,", 11), ",")[:11] },
		"bad label":                  func(r *budgetRequest) { r.Labels = []string{"-bad-"} },
		"repeated label":             func(r *budgetRequest) { r.Labels = []string{"a", "a"} },
		"bad amount":                 func(r *budgetRequest) { r.Limit.Amount = "0" },
		"bad period":                 func(r *budgetRequest) { r.Limit.Period = "year" },
		"bad action":                 func(r *budgetRequest) { r.Limit.Action = "warn" },
		"bad block point":            func(r *budgetRequest) { r.Limit.BlockAt = ptr(int32(200)) },
		"block point on allow":       func(r *budgetRequest) { r.Limit.Action, r.Limit.BlockAt = "allow", ptr(int32(50)) },
		"bad split type":             func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "team"} },
		"split expression on a type": func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "agent", Expression: ptr("x")} },
		"split attribute no expr":    func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "attribute"} },
		"split expression invalid":   func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "attribute", Expression: ptr("((")} },
		"split expression wrong type": func(r *budgetRequest) {
			r.Limit.SplitBy = &spec.BudgetSplit{Type: "attribute", Expression: ptr("true")}
		},
		"split against a filter": func(r *budgetRequest) {
			r.Limit.SplitBy = &spec.BudgetSplit{Type: "project"}
		},
		"too many filters": func(r *budgetRequest) {
			r.Filters = nil
			for i := 0; i < maxBudgetFilters+1; i++ {
				r.Filters = append(r.Filters, spec.BudgetFilter{Type: "project", Id: ptr(fmt.Sprintf("p%d", i))})
			}
		},
		"bad filter type": func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "team"}} },
		"attribute filter with id": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "attribute", Id: ptr("x"), Expression: ptr("true")}}
		},
		"attribute filter project": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "attribute", Project: ptr("p"), Expression: ptr("true")}}
		},
		"attribute filter no expr":    func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "attribute"}} },
		"attribute filter long expr":  func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{attribute(strings.Repeat("a", 5000))} },
		"attribute filter invalid":    func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{attribute("((")} },
		"attribute filter wrong type": func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{attribute("'text'")} },
		"expression on a typed filter": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("p"), Expression: ptr("true")}}
		},
		"empty id":               func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr(" ")}} },
		"provider without id":    func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "llmProvider"}} },
		"environment without id": func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "environment"}} },
		"agent without project":  func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "agent", Id: ptr("a")}} },
		"project on a project": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("a"), Project: ptr("p")}}
		},
		"any listed with others": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "project"}, {Type: "project", Id: ptr("p")}}
		},
		"repeated filter": func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("p")}, {Type: "project", Id: ptr("p")}}
		},
		"too many exemptions": func(r *budgetRequest) {
			r.Exemptions = nil
			for i := 0; i < maxBudgetExemptions+1; i++ {
				r.Exemptions = append(r.Exemptions, spec.BudgetExemption{Type: "project", Id: ptr(fmt.Sprintf("p%d", i))})
			}
		},
		"project exemption":     func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "project"}} },
		"provider exemption":    func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "llmProvider"}} },
		"environment exemption": func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "environment"}} },
		"agent exemption":       func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "agent", Id: ptr("a")}} },
		"attribute exemption":   func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "attribute"}} },
		"attribute exemption invalid": func(r *budgetRequest) {
			r.Exemptions = []spec.BudgetExemption{{Type: "attribute", Expression: ptr("((")}}
		},
		"exemption type": func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "team"}} },
		"no thresholds":  func(r *budgetRequest) { r.Warnings = &spec.BudgetWarnings{Channels: []string{"c"}} },
		"bad threshold": func(r *budgetRequest) {
			r.Warnings = &spec.BudgetWarnings{Thresholds: []int32{0, 150}, Channels: []string{"c"}}
		},
		"repeated threshold": func(r *budgetRequest) {
			r.Warnings = &spec.BudgetWarnings{Thresholds: []int32{80, 80}, Channels: []string{"c"}}
		},
		"no channels": func(r *budgetRequest) { r.Warnings = &spec.BudgetWarnings{Thresholds: []int32{80}} },
		"repeated channel": func(r *budgetRequest) {
			r.Warnings = &spec.BudgetWarnings{Thresholds: []int32{80}, Channels: []string{"c", "c"}}
		},
		"NUL in name":      func(r *budgetRequest) { r.Name = "a\x00b" },
		"NUL in label":     func(r *budgetRequest) { r.Labels = []string{"a\x00"} },
		"NUL in amount":    func(r *budgetRequest) { r.Limit.Amount = "1\x00" },
		"NUL in filter":    func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("a\x00")}} },
		"NUL in exemption": func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr("a\x00")}} },
		"NUL in channel": func(r *budgetRequest) {
			r.Warnings = &spec.BudgetWarnings{Thresholds: []int32{80}, Channels: []string{"a\x00"}}
		},
		"NUL in split":       func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "a\x00"} },
		"NUL in description": func(r *budgetRequest) { r.Description = ptr("a\x00") },
	}
}

// Messages are generic. The field is what names where.
func TestBudgetMessages_AreGeneric(t *testing.T) {
	seen := map[string]bool{}
	for name, mutate := range invalidRequests() {
		req := validRequest()
		mutate(&req)
		if name == "split against a filter" {
			req.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("p")}}
		}
		_, errs := validateBudget(req)
		require.NotEmpty(t, errs, name)
		for _, e := range errs {
			assertGeneric(t, e, name)
			assert.NotEmpty(t, e.Field, "%s: the field names where the message belongs", name)
			seen[e.Field+"\x00"+e.Message] = true
		}
	}
	assert.Greater(t, len(invalidRequests()), 40, "the table covers the validator's rules")
	assert.GreaterOrEqual(t, len(seen), 30, "and reaches many different (field, message) pairs")
}

// The pattern catches the wording it keeps out, so the guard above cannot go blind.
func TestBudgetMessages_PatternCatchesAPIWording(t *testing.T) {
	for _, old := range []string{
		"limit.splitBy.expression is not a valid CEL expression.",
		"filters[0].expression is not a valid CEL expression.",
		"limit.amount must be a decimal above zero.",
		"warnings.channels takes 1-20 channels.",
		"limit.blockAt applies only to the block action.",
		"groupBy must be one of project, agent.",
		"apiVersion must be gateway.api-platform.choreolabs.com/v1.",
		"An llmProvider filter needs an id.",
	} {
		assert.Regexp(t, apiWording, old)
	}
	assert.NotRegexp(t, apiWording, "Amount exceeds the organization limit.")
}

func TestBudgetMessages_OfTheKindAndTheEdit(t *testing.T) {
	add := func(e *BudgetError) { assertGeneric(t, e, "the kind and the edit") }
	_, e := budgetFromKind(spec.Budget{ApiVersion: "v9", Kind: models.BudgetKindName})
	add(e)
	_, e = budgetFromKind(spec.Budget{ApiVersion: models.BudgetAPIVersion, Kind: "Other"})
	add(e)
	blank := map[string]string{models.BudgetOrgAnnotation: " "}
	_, e = budgetFromKind(spec.Budget{
		ApiVersion: models.BudgetAPIVersion, Kind: models.BudgetKindName,
		Metadata: spec.BudgetMetadata{Annotations: &blank},
	})
	add(e)
	add(checkBudgetOrg(ptr("other"), "acme"))

	stored := models.BudgetConfig{Limit: models.BudgetLimit{Period: "month"}}
	req := validRequest()
	req.Limit.Amount = "x"
	_, errs := validateBudgetEdit(req.Name, stored, req)
	for _, err := range errs {
		add(err)
	}
}

func TestBudgetMessages_OfExpressions(t *testing.T) {
	for _, c := range []struct {
		expression string
		split      bool
	}{
		{"((", false}, {"1 + 1", false}, {"true", true}, {"request.Headers['x'] ", false},
	} {
		if err := checkBudgetExpression("filters[0].expression", c.expression, c.split); err != nil {
			assertGeneric(t, err, c.expression)
			assert.Equal(t, "filters[0].expression", err.Field)
		}
	}
	// The message is the same for every refusal of an expression; the field says which one.
	for field, split := range map[string]bool{"filters[0].expression": false, "exemptions[0].expression": false, "limit.splitBy.expression": true} {
		err := checkBudgetExpression(field, "((", split)
		require.NotNil(t, err)
		assert.Equal(t, "CEL expression is invalid", err.Message)
		assert.Equal(t, utils.ErrCodeInvalidExpression, err.Code)
		assert.Equal(t, field, err.Field)
	}
	assert.Equal(t, "CEL expression is invalid", checkBudgetExpression("filters[0].expression", "1 + 1", false).Message)
	assert.Equal(t, "CEL expression is invalid", checkBudgetExpression("limit.splitBy.expression", "true", true).Message)
}

func TestBudgetMessages_OfListAndCostQueries(t *testing.T) {
	var errs []*BudgetError
	for _, f := range [][]string{
		{"project"}, {"nothing:x"}, {"agent:justname"}, {"project:"}, {strings.Repeat("project:p,", 1) + "x", "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"},
	} {
		if _, err := parseCostFilters(f); err != nil {
			errs = append(errs, err)
		}
	}
	for _, f := range [][]string{{"project"}, {"nothing:x"}, {"project:"}} {
		if _, err := parseBudgetListFilters(f); err != nil {
			errs = append(errs, err)
		}
	}
	require.GreaterOrEqual(t, len(errs), 6)
	for _, e := range errs {
		assertGeneric(t, e, "a list or cost query")
	}
}

func TestBudgetMessages_OfNamesReferencesAndFiles(t *testing.T) {
	for label, e := range map[string]*BudgetError{
		"not found":         budgetNotFound(),
		"name taken":        budgetNameTaken(),
		"provider":          referenceNotFound("filters[0].id", "Referenced LLM provider not found"),
		"csv":               invalidCSV(""),
		"budget name":       invalidBudget("budgetName", msgName),
		"expression needed": invalidBudget("filters[0].expression", msgExpression),
	} {
		assertGeneric(t, e, label)
	}
	assert.Equal(t, "Budget already exists", budgetNameTaken().Message)
	assert.Equal(t, "name", budgetNameTaken().Field)
	assert.Equal(t, "Budget not found", budgetNotFound().Message)
	assert.Equal(t, "CSV file is invalid", invalidCSV("").Message)
	assert.Equal(t, "amount", invalidCSV("amount").Field)
}

// The messages of the vocabulary are all generic, so a new one cannot go in as a sentence.
func TestBudgetMessages_VocabularyIsGeneric(t *testing.T) {
	for _, m := range []string{
		msgBudget, msgName, msgDescription, msgStatus, msgLabel, msgLabels, msgText, msgOrg, msgAmount, msgPeriod,
		msgAction, msgBlockPoint, msgSplit, msgFilter, msgFilters, msgExemption, msgExemptions, msgThresholds,
		msgChannels, msgExpression, msgQuery, msgCSV, msgChange, msgReadOnly, msgExists, msgNotFound, msgNameRepeated,
	} {
		assertGenericMessage(t, m, m)
	}
}

// A CSV row's error is the column, the code and a generic message; no row carries a sentence.
func TestBudgetMessages_OfCSVRowsAreGenericAndNameTheColumn(t *testing.T) {
	for column := range map[string]bool{
		csvName: true, csvDisplayName: true, csvDescription: true, csvAmount: true, csvPeriod: true, csvAction: true,
		csvBlockAt: true, csvSplitBy: true, csvSplitByExpression: true, csvProvider: true, csvProject: true,
		csvAgent: true, csvAPIKey: true, csvEnvironment: true, csvAttributes: true, csvExemptions: true,
		csvThresholds: true, csvChannels: true, csvLabels: true, "unknown": true,
	} {
		assertGenericMessage(t, columnMessage(column), column)
	}
	row := &importRow{}
	checkCSVColumns(map[string]string{csvName: "Not Valid", csvAmount: "0", csvPeriod: "year", csvAction: "warn", csvBlockAt: "200", csvThresholds: "0"}, row)
	require.NotEmpty(t, row.errs)
	for _, e := range row.errs {
		require.NotNil(t, e.Column)
		assertGenericMessage(t, e.Message, *e.Column)
	}
}
