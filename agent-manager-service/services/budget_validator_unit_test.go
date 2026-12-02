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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

func ptr[T any](v T) *T { return &v }

// validRequest is the budget of the WSO2 API Platform team: 100 USD a month for its OpenAI usage.
func validRequest() budgetRequest {
	return budgetRequest{
		Name:        "api-platform-openai",
		DisplayName: ptr("API Platform on OpenAI"),
		Limit:       spec.BudgetLimit{Amount: "100.00", Period: "month", Action: "block"},
		Filters: []spec.BudgetFilter{
			{Type: "llmProvider", Id: ptr("openai")},
			{Type: "project", Id: ptr("api-platform")},
		},
		Warnings: &spec.BudgetWarnings{Thresholds: []int32{80, 100}, Channels: []string{"platform-slack"}},
		Labels:   []string{"finance"},
	}
}

// errorFields lists "field:code" of every error, so a case names what it expects.
func errorFields(errs []*BudgetError) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Field+":"+e.Code)
	}
	return out
}

func TestValidateBudget_ValidFillsDefaults(t *testing.T) {
	cfg, errs := validateBudget(validRequest())

	require.Empty(t, errs)
	assert.Equal(t, "API Platform on OpenAI", cfg.DisplayName)
	assert.Equal(t, models.BudgetStatusActive, cfg.Status, "status defaults to active")
	require.NotNil(t, cfg.Limit.BlockAt)
	assert.Equal(t, int32(100), *cfg.Limit.BlockAt, "a block limit blocks at 100% unless told otherwise")
	assert.Equal(t, "100.00", cfg.Limit.Amount, "the amount is stored as sent, never rounded")
	assert.Equal(t, []string{"finance"}, cfg.Labels)
}

func TestValidateBudget_DisplayNameDefaultsToName(t *testing.T) {
	req := validRequest()
	req.DisplayName = ptr("  ")

	cfg, errs := validateBudget(req)

	require.Empty(t, errs)
	assert.Equal(t, "api-platform-openai", cfg.DisplayName)
}

func TestValidateBudget_Fields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(r *budgetRequest)
		want   []string
	}{
		{"name with capitals", func(r *budgetRequest) { r.Name = "API-Platform" }, []string{"name:VALIDATION_ERROR"}},
		{"name ending in a dash", func(r *budgetRequest) { r.Name = "platform-" }, []string{"name:VALIDATION_ERROR"}},
		{"name over 63 characters", func(r *budgetRequest) { r.Name = strings.Repeat("a", 64) }, []string{"name:VALIDATION_ERROR"}},
		{"amount is zero", func(r *budgetRequest) { r.Limit.Amount = "0.00" }, []string{"limit.amount:VALIDATION_ERROR"}},
		{"amount has three decimals", func(r *budgetRequest) { r.Limit.Amount = "1.005" }, []string{"limit.amount:VALIDATION_ERROR"}},
		{"amount in exponent form", func(r *budgetRequest) { r.Limit.Amount = "1e3" }, []string{"limit.amount:VALIDATION_ERROR"}},
		{"amount with a leading zero", func(r *budgetRequest) { r.Limit.Amount = "010.00" }, []string{"limit.amount:VALIDATION_ERROR"}},
		{"amount over 12 whole digits", func(r *budgetRequest) { r.Limit.Amount = "1234567890123" }, []string{"limit.amount:VALIDATION_ERROR"}},
		{"amount under a dollar is fine", func(r *budgetRequest) { r.Limit.Amount = "0.05" }, nil},
		{"period is year", func(r *budgetRequest) { r.Limit.Period = "year" }, []string{"limit.period:VALIDATION_ERROR"}},
		{"action is soft", func(r *budgetRequest) { r.Limit.Action = "soft" }, []string{"limit.action:VALIDATION_ERROR"}},
		{"blockAt 0", func(r *budgetRequest) { r.Limit.BlockAt = ptr(int32(0)) }, []string{"limit.blockAt:VALIDATION_ERROR"}},
		{"blockAt 101", func(r *budgetRequest) { r.Limit.BlockAt = ptr(int32(101)) }, []string{"limit.blockAt:VALIDATION_ERROR"}},
		{"blockAt 95", func(r *budgetRequest) { r.Limit.BlockAt = ptr(int32(95)) }, nil},
		{"blockAt on allow", func(r *budgetRequest) {
			r.Limit.Action, r.Limit.BlockAt = "allow", ptr(int32(90))
		}, []string{"limit.blockAt:VALIDATION_ERROR"}},
		{"status paused", func(r *budgetRequest) { r.Status = ptr("paused") }, []string{"status:VALIDATION_ERROR"}},
		{"description over 1023 characters", func(r *budgetRequest) {
			r.Description = ptr(strings.Repeat("d", 1024))
		}, []string{"description:VALIDATION_ERROR"}},
		{"display name over 255 characters", func(r *budgetRequest) {
			r.DisplayName = ptr(strings.Repeat("n", 256))
		}, []string{"displayName:VALIDATION_ERROR"}},
		{"label with a space", func(r *budgetRequest) { r.Labels = []string{"cost centre"} }, []string{"metadata.labels:VALIDATION_ERROR"}},
		{"label twice", func(r *budgetRequest) { r.Labels = []string{"finance", "finance"} }, []string{"metadata.labels:VALIDATION_ERROR"}},
		{"eleven labels", func(r *budgetRequest) {
			r.Labels = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
		}, []string{"metadata.labels:VALIDATION_ERROR"}},
		{"threshold 0", func(r *budgetRequest) { r.Warnings.Thresholds = []int32{0} }, []string{"warnings.thresholds[0]:VALIDATION_ERROR"}},
		{"threshold above 1000", func(r *budgetRequest) { r.Warnings.Thresholds = []int32{1001} }, []string{"warnings.thresholds[0]:VALIDATION_ERROR"}},
		{"threshold twice", func(r *budgetRequest) { r.Warnings.Thresholds = []int32{80, 80} }, []string{"warnings.thresholds[1]:VALIDATION_ERROR"}},
		{"threshold above 100 is allowed", func(r *budgetRequest) { r.Warnings.Thresholds = []int32{120} }, nil},
		{"no thresholds", func(r *budgetRequest) { r.Warnings.Thresholds = nil }, []string{"warnings.thresholds:VALIDATION_ERROR"}},
		{"no channels", func(r *budgetRequest) { r.Warnings.Channels = nil }, []string{"warnings.channels:VALIDATION_ERROR"}},
		{"blank channel", func(r *budgetRequest) { r.Warnings.Channels = []string{" "} }, []string{"warnings.channels[0]:VALIDATION_ERROR"}},
		{"channel twice", func(r *budgetRequest) {
			r.Warnings.Channels = []string{"platform-slack", " platform-slack"}
		}, []string{"warnings.channels[1]:VALIDATION_ERROR"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRequest()
			tt.mutate(&req)

			_, errs := validateBudget(req)

			assert.Equal(t, tt.want, errorFields(errs))
		})
	}
}

func TestValidateBudget_ReportsEveryErrorAtOnce(t *testing.T) {
	req := validRequest()
	req.Name = "Bad Name"
	req.Limit = spec.BudgetLimit{Amount: "-5", Period: "decade", Action: "stop"}
	req.Warnings = &spec.BudgetWarnings{Thresholds: []int32{0}, Channels: []string{}}

	cfg, errs := validateBudget(req)

	assert.Nil(t, cfg)
	assert.Equal(t, []string{
		"name:VALIDATION_ERROR", "limit.amount:VALIDATION_ERROR", "limit.period:VALIDATION_ERROR",
		"limit.action:VALIDATION_ERROR", "warnings.thresholds[0]:VALIDATION_ERROR", "warnings.channels:VALIDATION_ERROR",
	}, errorFields(errs))
}

func TestValidateBudget_Filters(t *testing.T) {
	tests := []struct {
		name    string
		filters []spec.BudgetFilter
		want    []string
	}{
		{"none counts all usage", nil, nil},
		{"unknown type", []spec.BudgetFilter{{Type: "user", Id: ptr("u")}}, []string{"filters[0].type:VALIDATION_ERROR"}},
		{"llmProvider needs an id", []spec.BudgetFilter{{Type: "llmProvider"}}, []string{"filters[0].id:VALIDATION_ERROR"}},
		{"blank id", []spec.BudgetFilter{{Type: "project", Id: ptr(" ")}}, []string{"filters[0].id:VALIDATION_ERROR"}},
		{"project without an id is any project", []spec.BudgetFilter{{Type: "project"}}, nil},
		{"any project cannot be listed with a named one", []spec.BudgetFilter{
			{Type: "project"}, {Type: "project", Id: ptr("api-platform")},
		}, []string{"filters[0].id:VALIDATION_ERROR"}},
		{"two projects are alternatives", []spec.BudgetFilter{
			{Type: "project", Id: ptr("api-platform")}, {Type: "project", Id: ptr("billing")},
		}, nil},
		{"the same project twice", []spec.BudgetFilter{
			{Type: "project", Id: ptr("billing")}, {Type: "project", Id: ptr("billing")},
		}, []string{"filters[1]:VALIDATION_ERROR"}},
		{"agent with its project", []spec.BudgetFilter{{Type: "agent", Id: ptr("returns-bot"), Project: ptr("online-shop")}}, nil},
		{"agent without its project", []spec.BudgetFilter{{Type: "agent", Id: ptr("returns-bot")}}, []string{"filters[0].project:VALIDATION_ERROR"}},
		{"project only on an agent", []spec.BudgetFilter{{Type: "apiKey", Id: ptr("k"), Project: ptr("p")}}, []string{"filters[0].project:VALIDATION_ERROR"}},
		{"expression on a project", []spec.BudgetFilter{{Type: "project", Id: ptr("p"), Expression: ptr("true")}}, []string{"filters[0].expression:VALIDATION_ERROR"}},
		{"environment with an id", []spec.BudgetFilter{{Type: "environment", Id: ptr("production")}}, nil},
		{"environment needs an id", []spec.BudgetFilter{{Type: "environment"}}, []string{"filters[0].id:VALIDATION_ERROR"}},
		{"environment takes no project", []spec.BudgetFilter{{Type: "environment", Id: ptr("production"), Project: ptr("p")}}, []string{"filters[0].project:VALIDATION_ERROR"}},
		{"two environments are alternatives", []spec.BudgetFilter{
			{Type: "environment", Id: ptr("production")}, {Type: "environment", Id: ptr("staging")},
		}, nil},
		{"the same environment twice", []spec.BudgetFilter{
			{Type: "environment", Id: ptr("production")}, {Type: "environment", Id: ptr("production")},
		}, []string{"filters[1]:VALIDATION_ERROR"}},
		{"attribute needs an expression", []spec.BudgetFilter{{Type: "attribute"}}, []string{"filters[0].expression:VALIDATION_ERROR"}},
		{"attribute takes no id", []spec.BudgetFilter{{Type: "attribute", Id: ptr("x"), Expression: ptr("true")}}, []string{"filters[0].id:VALIDATION_ERROR"}},
		{"attribute filters may repeat", []spec.BudgetFilter{
			{Type: "attribute", Expression: ptr(`request.auth.claims.org == "wso2"`)},
			{Type: "attribute", Expression: ptr(`request.auth.claims.org == "wso2"`)},
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRequest()
			req.Filters = tt.filters

			_, errs := validateBudget(req)

			assert.Equal(t, tt.want, errorFields(errs))
		})
	}
}

func TestValidateBudget_TooManyFilters(t *testing.T) {
	req := validRequest()
	req.Filters = nil
	for i := 0; i < 21; i++ {
		req.Filters = append(req.Filters, spec.BudgetFilter{Type: "attribute", Expression: ptr("true")})
	}

	_, errs := validateBudget(req)

	assert.Equal(t, []string{"filters:VALIDATION_ERROR"}, errorFields(errs))
}

func TestValidateBudget_SplitBy(t *testing.T) {
	tests := []struct {
		name    string
		split   *spec.BudgetSplit
		filters []spec.BudgetFilter
		want    []string
	}{
		{"by agent", &spec.BudgetSplit{Type: "agent"}, nil, nil},
		{"unknown type", &spec.BudgetSplit{Type: "user"}, nil, []string{"limit.splitBy.type:VALIDATION_ERROR"}},
		{"by environment", &spec.BudgetSplit{Type: "environment"}, nil, nil},
		{"by environment, among other filters", &spec.BudgetSplit{Type: "environment"}, []spec.BudgetFilter{{Type: "project", Id: ptr("billing")}}, nil},
		{
			"cannot split by environment when a filter names one", &spec.BudgetSplit{Type: "environment"},
			[]spec.BudgetFilter{{Type: "environment", Id: ptr("production")}},
			[]string{"limit.splitBy.type:VALIDATION_ERROR"},
		},
		{"expression on an environment split", &spec.BudgetSplit{Type: "environment", Expression: ptr("x")}, nil, []string{"limit.splitBy.expression:VALIDATION_ERROR"}},
		{"expression on a project split", &spec.BudgetSplit{Type: "project", Expression: ptr("x")}, nil, []string{"limit.splitBy.expression:VALIDATION_ERROR"}},
		{"attribute split needs an expression", &spec.BudgetSplit{Type: "attribute"}, nil, []string{"limit.splitBy.expression:VALIDATION_ERROR"}},
		{"attribute split by a claim", &spec.BudgetSplit{Type: "attribute", Expression: ptr(`request.auth.claims.sub`)}, nil, nil},
		{"attribute split returning bool", &spec.BudgetSplit{Type: "attribute", Expression: ptr(`1 == 1`)}, nil, []string{"limit.splitBy.expression:INVALID_EXPRESSION"}},
		{
			"cannot split by the type of a one-value filter", &spec.BudgetSplit{Type: "project"},
			[]spec.BudgetFilter{{Type: "project", Id: ptr("billing")}},
			[]string{"limit.splitBy.type:VALIDATION_ERROR"},
		},
		{
			"may split an any-value filter by its own type", &spec.BudgetSplit{Type: "project"},
			[]spec.BudgetFilter{{Type: "project"}},
			nil,
		},
		{
			"attribute split is not blocked by a filter", &spec.BudgetSplit{Type: "attribute", Expression: ptr(`request.auth.claims.sub`)},
			[]spec.BudgetFilter{{Type: "project", Id: ptr("billing")}},
			nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRequest()
			req.Limit.SplitBy, req.Filters = tt.split, tt.filters

			_, errs := validateBudget(req)

			assert.Equal(t, tt.want, errorFields(errs))
		})
	}
}

func TestValidateBudget_Exemptions(t *testing.T) {
	tests := []struct {
		name string
		in   spec.BudgetExemption
		want []string
	}{
		{"project", spec.BudgetExemption{Type: "project", Id: ptr("billing")}, nil},
		{"project with a project field", spec.BudgetExemption{Type: "project", Id: ptr("billing"), Project: ptr("x")}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"agent with its project", spec.BudgetExemption{Type: "agent", Id: ptr("returns-bot"), Project: ptr("online-shop")}, nil},
		{"agent without its project", spec.BudgetExemption{Type: "agent", Id: ptr("returns-bot")}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"provider without an id", spec.BudgetExemption{Type: "llmProvider"}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"environment", spec.BudgetExemption{Type: "environment", Id: ptr("staging")}, nil},
		{"environment without an id", spec.BudgetExemption{Type: "environment"}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"environment with a project", spec.BudgetExemption{Type: "environment", Id: ptr("staging"), Project: ptr("x")}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"attribute", spec.BudgetExemption{Type: "attribute", Expression: ptr(`request.auth.claims.role == "admin"`)}, nil},
		{"attribute with an id", spec.BudgetExemption{Type: "attribute", Id: ptr("x"), Expression: ptr("true")}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"attribute without an expression", spec.BudgetExemption{Type: "attribute"}, []string{"exemptions[0]:VALIDATION_ERROR"}},
		{"unknown type", spec.BudgetExemption{Type: "user", Id: ptr("u")}, []string{"exemptions[0].type:VALIDATION_ERROR"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRequest()
			req.Exemptions = []spec.BudgetExemption{tt.in}

			_, errs := validateBudget(req)

			assert.Equal(t, tt.want, errorFields(errs))
		})
	}
}

func TestCheckBudgetExpression(t *testing.T) {
	tests := []struct {
		name  string
		expr  string
		split bool
		want  string // the error code, or empty when the expression passes
	}{
		{"claim comparison", `request.auth.claims.org == "wso2"`, false, ""},
		{"dynamic claim passes as a condition", `request.auth.claims.premium`, false, ""},
		{"claim as a split value", `request.auth.claims.sub`, true, ""},
		{"list as a split value", `["a", "b"]`, true, ""},
		{"does not compile", `request.auth.claims.org ==`, false, utils.ErrCodeInvalidExpression},
		{"undeclared variable", `user.name == "x"`, false, utils.ErrCodeInvalidExpression},
		{"string where bool is required", `"admin"`, false, utils.ErrCodeInvalidExpression},
		{"int where a string is required for split", `1 + 1`, true, utils.ErrCodeInvalidExpression},
		{"too costly on every request", `[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20].all(a, ` +
			`[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20].all(b, ` +
			`[1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20].all(c, a + b + c > 0)))`, false, utils.ErrCodeInvalidExpression},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkBudgetExpression("filters[0].expression", tt.expr, tt.split)

			if tt.want == "" {
				assert.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			assert.Equal(t, tt.want, err.Code)
			assert.Equal(t, "filters[0].expression", err.Field)
		})
	}
}

func TestValidateBudget_ExpressionLength(t *testing.T) {
	req := validRequest()
	req.Filters = []spec.BudgetFilter{{Type: "attribute", Expression: ptr(`"` + strings.Repeat("a", 1025) + `" == "b"`)}}

	_, errs := validateBudget(req)

	assert.Equal(t, []string{"filters[0].expression:VALIDATION_ERROR"}, errorFields(errs))
}

func TestBudgetFromKind(t *testing.T) {
	kind := func() spec.Budget {
		return spec.Budget{
			ApiVersion: models.BudgetAPIVersion, Kind: models.BudgetKindName,
			Metadata: spec.BudgetMetadata{Name: "org-ceiling"},
			Spec:     spec.BudgetSpec{Limit: spec.BudgetLimit{Amount: "5000.00", Period: "month", Action: "block"}},
		}
	}

	t.Run("wrong apiVersion", func(t *testing.T) {
		k := kind()
		k.ApiVersion = "v1"
		_, err := budgetFromKind(k)
		require.NotNil(t, err)
		assert.Equal(t, "apiVersion", err.Field)
	})
	t.Run("wrong kind", func(t *testing.T) {
		k := kind()
		k.Kind = "Policy"
		_, err := budgetFromKind(k)
		require.NotNil(t, err)
		assert.Equal(t, "kind", err.Field)
	})
	t.Run("other annotations are ignored", func(t *testing.T) {
		k := kind()
		k.Metadata.Annotations = &map[string]string{"gateway.api-platform.wso2.com/project-id": "billing"}
		req, err := budgetFromKind(k)
		require.Nil(t, err)
		assert.Nil(t, req.OrgID)
	})
	t.Run("a blank org-id annotation is refused", func(t *testing.T) {
		k := kind()
		k.Metadata.Annotations = &map[string]string{models.BudgetOrgAnnotation: " "}
		_, err := budgetFromKind(k)
		require.NotNil(t, err)
		assert.Equal(t, "metadata.annotations", err.Field)
	})
	t.Run("the org-id annotation must be the path organization", func(t *testing.T) {
		k := kind()
		k.Metadata.Annotations = &map[string]string{models.BudgetOrgAnnotation: "acme"}
		req, err := budgetFromKind(k)
		require.Nil(t, err)
		assert.Nil(t, checkBudgetOrg(req.OrgID, "acme"))
		mismatch := checkBudgetOrg(req.OrgID, "wso2")
		require.NotNil(t, mismatch)
		assert.Equal(t, "metadata.annotations", mismatch.Field)
	})
}

func TestBudgetError_UnwrapsToItsSentinel(t *testing.T) {
	assert.ErrorIs(t, budgetNotFound(), utils.ErrBudgetNotFound)
	assert.ErrorIs(t, budgetNameTaken(), utils.ErrBudgetAlreadyExists)
	assert.ErrorIs(t, newBudgetError(utils.ErrCodeBudgetReadOnly, "", "m"), utils.ErrBudgetReadOnly)
	assert.ErrorIs(t, invalidBudget("name", "m"), utils.ErrInvalidInput)
	assert.ErrorIs(t, referenceNotFound("filters[0].id", "m"), utils.ErrReferenceNotFound)
}

// A NUL character or invalid UTF-8 in any text of a request is a validation error that names the
// field: PostgreSQL rejects both, and it must never get as far as a server error.
func TestValidateBudget_RefusesTextPostgreSQLRejects(t *testing.T) {
	bad := "a\x00b"
	tests := map[string]struct {
		mutate func(r *budgetRequest)
		field  string
	}{
		"name":              {func(r *budgetRequest) { r.Name = bad }, "name"},
		"displayName":       {func(r *budgetRequest) { r.DisplayName = ptr(bad) }, "displayName"},
		"description":       {func(r *budgetRequest) { r.Description = ptr(bad) }, "description"},
		"description utf-8": {func(r *budgetRequest) { r.Description = ptr("a\xffb") }, "description"},
		"label":             {func(r *budgetRequest) { r.Labels = []string{bad} }, "metadata.labels"},
		"filter id":         {func(r *budgetRequest) { r.Filters[1].Id = ptr(bad) }, "filters[1].id"},
		"filter project": {func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "agent", Id: ptr("returns-bot"), Project: ptr(bad)}}
		}, "filters[0].project"},
		"filter expression": {func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "attribute", Expression: ptr("request.auth.claims.sub == '" + bad + "'")}}
		}, "filters[0].expression"},
		"exemption id": {func(r *budgetRequest) {
			r.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr(bad)}}
		}, "exemptions[0].id"},
		"split expression": {func(r *budgetRequest) {
			r.Limit.SplitBy = &spec.BudgetSplit{Type: "attribute", Expression: ptr("request.auth.claims." + bad)}
		}, "limit.splitBy.expression"},
		"channel": {func(r *budgetRequest) { r.Warnings.Channels = []string{bad} }, "warnings.channels[0]"},
		"org-id":  {func(r *budgetRequest) { r.OrgID = ptr(bad) }, "metadata.annotations"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			req := validRequest()
			tt.mutate(&req)

			_, errs := validateBudget(req)
			require.Len(t, errs, 1, errorFields(errs))
			assert.Equal(t, tt.field+":"+utils.ErrCodeValidation, errorFields(errs)[0])
			assert.NotContains(t, errs[0].Message, "\x00", "the message never echoes the text")

			_, errs = validateBudgetEdit(req.Name, models.BudgetConfig{
				Limit: models.BudgetLimit{Period: "month", SplitBy: nil},
			}, req)
			require.NotEmpty(t, errs)
			assert.Equal(t, tt.field, errs[0].Field)
		})
	}
}

// TestValidateBudget_AttributeMessages keeps the messages of an attribute with no expression the ones
// the amp-2.x control plane answers with, so both control planes say the same to a client.
func TestValidateBudget_AttributeMessages(t *testing.T) {
	v := &budgetValidator{}
	v.split(&spec.BudgetSplit{Type: "attribute"})
	v.filters([]spec.BudgetFilter{{Type: "attribute"}})
	v.exemptions([]spec.BudgetExemption{{Type: "attribute"}})
	var got []string
	for _, e := range v.errs {
		got = append(got, e.Field+": "+e.Message)
	}
	assert.Equal(t, []string{
		"limit.splitBy.expression: CEL expression is invalid",
		"filters[0].expression: CEL expression is invalid",
		"exemptions[0]: Exemption is invalid",
	}, got)
}
