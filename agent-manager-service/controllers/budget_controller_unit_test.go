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

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/middleware"
	"github.com/wso2/agent-manager/agent-manager-service/services"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// stubBudgets is a BudgetService whose methods are the funcs a test sets; the rest panic.
type stubBudgets struct {
	services.BudgetService
	create func(ctx context.Context, ouID, org, by string, kind spec.Budget) (*spec.Budget, error)
	update func(ctx context.Context, ouID, org, name string, kind spec.Budget) (*spec.Budget, error)
	list   func(ctx context.Context, ouID, org string, q services.BudgetListQuery) (*spec.BudgetListResponse, error)
	imp    func(ctx context.Context, file io.Reader, opts services.BudgetImportOptions) (*spec.BudgetImportResult, error)
	del    func(ctx context.Context, ouID, name string) error
}

func (s *stubBudgets) Create(ctx context.Context, ouID, org, by string, kind spec.Budget) (*spec.Budget, error) {
	return s.create(ctx, ouID, org, by, kind)
}

func (s *stubBudgets) Update(ctx context.Context, ouID, org, name string, kind spec.Budget) (*spec.Budget, error) {
	return s.update(ctx, ouID, org, name, kind)
}

func (s *stubBudgets) List(ctx context.Context, ouID, org string, q services.BudgetListQuery) (*spec.BudgetListResponse, error) {
	return s.list(ctx, ouID, org, q)
}

func (s *stubBudgets) Import(
	ctx context.Context, _, _, _ string, file io.Reader, opts services.BudgetImportOptions,
) (*spec.BudgetImportResult, error) {
	return s.imp(ctx, file, opts)
}

func (s *stubBudgets) Delete(ctx context.Context, ouID, name string) error {
	return s.del(ctx, ouID, name)
}

const budgetJSON = `{
  "apiVersion": "gateway.api-platform.choreolabs.com/v1",
  "kind": "Budget",
  "metadata": {"name": "api-platform-openai", "labels": ["finance"],
               "annotations": {"gateway.api-platform.wso2.com/org-id": "wso2"}},
  "spec": {"limit": {"amount": "100.00", "period": "month", "action": "block"},
           "filters": [{"type": "llmProvider", "id": "openai"}]},
  "status": {"origin": "gatewayApi", "createdAt": "2026-06-01T00:00:00Z", "updatedAt": "2026-06-01T00:00:00Z"}
}`

const budgetYAML = `apiVersion: gateway.api-platform.choreolabs.com/v1
kind: Budget
metadata:
  name: api-platform-openai
spec:
  limit:
    amount: "100.00"
    period: month
    action: block
  filters:
    - type: llmProvider
      id: openai
`

func budgetRequestFor(method, target, contentType, body string) *http.Request {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.SetPathValue(PathParamBudgetName, "api-platform-openai")
	return r.WithContext(middleware.WithResolvedOrg(r.Context(), middleware.ResolvedOrg{OuHandle: "wso2", OUID: "ou-wso2"}))
}

func errorBody(t *testing.T, w *httptest.ResponseRecorder) spec.ErrorResponse {
	t.Helper()
	var e spec.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e))
	return e
}

func TestBudgetController_CreateReadsJSONAndYAML(t *testing.T) {
	for name, tt := range map[string]struct{ contentType, body string }{
		"json":                  {"application/json", budgetJSON},
		"yaml":                  {"application/yaml", budgetYAML},
		"x-yaml with a charset": {"application/x-yaml; charset=utf-8", budgetYAML},
		"text/yaml":             {"text/yaml", budgetYAML},
	} {
		t.Run(name, func(t *testing.T) {
			var got spec.Budget
			var gotOU, gotOrg string
			c := NewBudgetController(&stubBudgets{create: func(_ context.Context, ouID, org, _ string, kind spec.Budget) (*spec.Budget, error) {
				gotOU, gotOrg, got = ouID, org, kind
				return &kind, nil
			}})
			w := httptest.NewRecorder()

			c.CreateBudget(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets", tt.contentType, tt.body))

			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
			assert.Equal(t, "ou-wso2", gotOU)
			assert.Equal(t, "wso2", gotOrg, "the organization comes from the path, not the body")
			assert.Equal(t, "api-platform-openai", got.Metadata.Name)
			assert.Equal(t, "100.00", got.Spec.Limit.Amount, "the amount stays a string")
			assert.Nil(t, got.Status, "status is the server's and ignored in a request")
		})
	}
}

func TestBudgetController_CreateRefusesWhatItCannotRead(t *testing.T) {
	tests := map[string]struct{ contentType, body string }{
		"unknown field":         {"application/json", strings.Replace(budgetJSON, `"kind": "Budget"`, `"kind": "Budget", "owner": "billing"`, 1)},
		"unknown spec field":    {"application/json", strings.Replace(budgetJSON, `"filters"`, `"consumers": [], "filters"`, 1)},
		"not JSON":              {"application/json", `{"apiVersion":`},
		"amount as number":      {"application/json", strings.Replace(budgetJSON, `"100.00"`, `100.0`, 1)},
		"unreadable YAML":       {"application/yaml", "metadata: [unclosed"},
		"unknown field in YAML": {"application/yaml", budgetYAML + "owner: billing\n"},
		"too large":             {"application/json", `{"pad":"` + strings.Repeat("x", 1<<20) + `"}`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := NewBudgetController(&stubBudgets{}) // the service must not be reached
			w := httptest.NewRecorder()

			c.CreateBudget(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets", tt.contentType, tt.body))

			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, utils.ErrCodeValidation, errorBody(t, w).Code)
		})
	}
}

func TestBudgetController_MapsServiceErrorsToStatuses(t *testing.T) {
	budgetErr := func(code, field string) error {
		return &services.BudgetError{Code: code, Field: field, Message: "message for " + code}
	}
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantField  string
	}{
		{"validation", budgetErr(utils.ErrCodeValidation, "limit.amount"), http.StatusBadRequest, utils.ErrCodeValidation, "limit.amount"},
		{"reference", budgetErr(utils.ErrCodeReferenceNotFound, "filters[0].id"), http.StatusBadRequest, utils.ErrCodeReferenceNotFound, "filters[0].id"},
		{"channel", budgetErr(utils.ErrCodeChannelNotAvailable, "warnings.channels[0]"), http.StatusBadRequest, utils.ErrCodeChannelNotAvailable, "warnings.channels[0]"},
		{"expression", budgetErr(utils.ErrCodeInvalidExpression, "filters[0].expression"), http.StatusBadRequest, utils.ErrCodeInvalidExpression, "filters[0].expression"},
		{"already exists", budgetErr(utils.ErrCodeBudgetAlreadyExists, "name"), http.StatusConflict, utils.ErrCodeBudgetAlreadyExists, "name"},
		{"read-only", budgetErr(utils.ErrCodeBudgetReadOnly, ""), http.StatusConflict, utils.ErrCodeBudgetReadOnly, ""},
		{"not found", budgetErr(utils.ErrCodeBudgetNotFound, ""), http.StatusNotFound, utils.ErrCodeBudgetNotFound, ""},
		{"wrapped refusal", errors.Join(errors.New("context"), budgetErr(utils.ErrCodeBudgetNotFound, "")), http.StatusNotFound, utils.ErrCodeBudgetNotFound, ""},
		{"unexpected failure", errors.New("pq: connection refused"), http.StatusInternalServerError, "INTERNAL_ERROR", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewBudgetController(&stubBudgets{create: func(context.Context, string, string, string, spec.Budget) (*spec.Budget, error) {
				return nil, tt.err
			}})
			w := httptest.NewRecorder()

			c.CreateBudget(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets", "application/json", budgetJSON))

			require.Equal(t, tt.wantStatus, w.Code)
			body := errorBody(t, w)
			assert.Equal(t, tt.wantCode, body.Code)
			if tt.wantStatus != http.StatusInternalServerError {
				assert.Equal(t, "message for "+tt.wantCode, body.Message)
				assert.Nil(t, body.Reason, "nothing but the message and the field is sent")
			}
			if tt.wantField == "" {
				assert.NotContains(t, body.AdditionalData, "field")
			} else {
				assert.Equal(t, tt.wantField, body.AdditionalData["field"])
			}
			if tt.wantStatus == http.StatusInternalServerError {
				assert.NotContains(t, w.Body.String(), "connection refused", "internal errors are not sent to the client")
			}
		})
	}
}

func TestBudgetController_UpdatePassesTheNameFromThePath(t *testing.T) {
	var gotName string
	c := NewBudgetController(&stubBudgets{update: func(_ context.Context, _, _, name string, kind spec.Budget) (*spec.Budget, error) {
		gotName = name
		return &kind, nil
	}})
	w := httptest.NewRecorder()

	c.UpdateBudget(w, budgetRequestFor(http.MethodPut, "/orgs/wso2/budgets/api-platform-openai", "application/json", budgetJSON))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "api-platform-openai", gotName)
}

func TestBudgetController_Delete(t *testing.T) {
	c := NewBudgetController(&stubBudgets{del: func(_ context.Context, ouID, name string) error {
		assert.Equal(t, "ou-wso2", ouID)
		assert.Equal(t, "api-platform-openai", name)
		return nil
	}})
	w := httptest.NewRecorder()

	c.DeleteBudget(w, budgetRequestFor(http.MethodDelete, "/orgs/wso2/budgets/api-platform-openai", "", ""))

	assert.Equal(t, http.StatusNoContent, w.Code)
	assert.Empty(t, w.Body.String())
}

func TestBudgetController_ListParameters(t *testing.T) {
	t.Run("passes the query to the service", func(t *testing.T) {
		var got services.BudgetListQuery
		c := NewBudgetController(&stubBudgets{list: func(_ context.Context, _, _ string, q services.BudgetListQuery) (*spec.BudgetListResponse, error) {
			got = q
			return spec.NewBudgetListResponse([]spec.Budget{}, 0, 5, 10), nil
		}})
		w := httptest.NewRecorder()

		c.ListBudgets(w, budgetRequestFor(http.MethodGet,
			"/orgs/wso2/budgets?filter=project:billing&filter=llmProvider:openai&label=finance&search=ceiling&status=limitReached&limit=5&offset=10", "", ""))

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, services.BudgetListQuery{
			Filters: []string{"project:billing", "llmProvider:openai"}, Labels: []string{"finance"},
			Search: "ceiling", Status: "limitReached", Limit: 5, Offset: 10,
		}, got)
	})

	for name, target := range map[string]string{
		"limit not a number": "/orgs/wso2/budgets?limit=many",
		"limit zero":         "/orgs/wso2/budgets?limit=0",
		"offset negative":    "/orgs/wso2/budgets?offset=-1",
		"too many labels":    "/orgs/wso2/budgets?" + strings.Repeat("label=a&", 11),
	} {
		t.Run(name, func(t *testing.T) {
			c := NewBudgetController(&stubBudgets{})
			w := httptest.NewRecorder()

			c.ListBudgets(w, budgetRequestFor(http.MethodGet, target, "", ""))

			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, utils.ErrCodeValidation, errorBody(t, w).Code)
		})
	}
}

func TestBudgetController_Import(t *testing.T) {
	importer := func(result *spec.BudgetImportResult, err error, got *services.BudgetImportOptions, file *string) *stubBudgets {
		return &stubBudgets{imp: func(_ context.Context, f io.Reader, opts services.BudgetImportOptions) (*spec.BudgetImportResult, error) {
			b, _ := io.ReadAll(f)
			*file, *got = string(b), opts
			return result, err
		}}
	}

	t.Run("a clean import is 200", func(t *testing.T) {
		var opts services.BudgetImportOptions
		var file string
		c := NewBudgetController(importer(&spec.BudgetImportResult{Applied: true, Summary: spec.BudgetImportSummary{Valid: 1, Created: 1}}, nil, &opts, &file))
		w := httptest.NewRecorder()

		c.ImportBudgets(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets/import?onExisting=update&dryRun=true", "text/csv; charset=utf-8", "name,amount\n"))

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, services.BudgetImportOptions{DryRun: true, OnExisting: "update"}, opts)
		assert.Equal(t, "name,amount\n", file)
	})

	t.Run("row errors are a 400 with the result", func(t *testing.T) {
		var opts services.BudgetImportOptions
		var file string
		c := NewBudgetController(importer(&spec.BudgetImportResult{Summary: spec.BudgetImportSummary{Error: 1}}, nil, &opts, &file))
		w := httptest.NewRecorder()

		c.ImportBudgets(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets/import", "text/csv", "x"))

		require.Equal(t, http.StatusBadRequest, w.Code)
		var result spec.BudgetImportResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		assert.Equal(t, int32(1), result.Summary.Error)
		assert.False(t, result.Applied)
	})

	t.Run("an unreadable file is INVALID_CSV", func(t *testing.T) {
		var opts services.BudgetImportOptions
		var file string
		refusal := &services.BudgetError{Code: utils.ErrCodeInvalidCSV, Message: "Unknown column"}
		c := NewBudgetController(importer(nil, refusal, &opts, &file))
		w := httptest.NewRecorder()

		c.ImportBudgets(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets/import", "text/csv", "x"))

		require.Equal(t, http.StatusBadRequest, w.Code)
		assert.Equal(t, utils.ErrCodeInvalidCSV, errorBody(t, w).Code)
	})

	for name, tt := range map[string]struct {
		target, contentType, body, code string
	}{
		"not text/csv":      {"/orgs/wso2/budgets/import", "application/json", "{}", utils.ErrCodeInvalidCSV},
		"no content type":   {"/orgs/wso2/budgets/import", "", "x", utils.ErrCodeInvalidCSV},
		"dryRun not a bool": {"/orgs/wso2/budgets/import?dryRun=maybe", "text/csv", "x", utils.ErrCodeValidation},
		"over 1 MB":         {"/orgs/wso2/budgets/import", "text/csv", strings.Repeat("x", services.MaxBudgetImportBytes+1), utils.ErrCodeInvalidCSV},
	} {
		t.Run(name, func(t *testing.T) {
			c := NewBudgetController(&stubBudgets{}) // the service must not be reached
			w := httptest.NewRecorder()

			c.ImportBudgets(w, budgetRequestFor(http.MethodPost, tt.target, tt.contentType, tt.body))

			require.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, tt.code, errorBody(t, w).Code)
		})
	}
}

// What the controller itself refuses (a query, a file, a body that cannot be read) is a generic
// message and nothing else: no reason, no field.
func TestBudgetController_OwnRefusalsAreGeneric(t *testing.T) {
	c := NewBudgetController(&stubBudgets{}) // the service must not be reached
	tests := []struct {
		name     string
		call     func(w http.ResponseWriter)
		wantCode string
		wantMsg  string
	}{
		{"file is not csv", func(w http.ResponseWriter) {
			c.ImportBudgets(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets/import", "application/json", "x"))
		}, utils.ErrCodeInvalidCSV, "CSV file is invalid"},
		{"dry run is not a boolean", func(w http.ResponseWriter) {
			c.ImportBudgets(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets/import?dryRun=maybe", "text/csv", "name\n"))
		}, utils.ErrCodeValidation, "Query is invalid"},
		{"offset is negative", func(w http.ResponseWriter) {
			c.ListBudgets(w, budgetRequestFor(http.MethodGet, "/orgs/wso2/budgets?offset=-1", "", ""))
		}, utils.ErrCodeValidation, "Query is invalid"},
		{"page size is not a number", func(w http.ResponseWriter) {
			c.ListBudgets(w, budgetRequestFor(http.MethodGet, "/orgs/wso2/budgets?limit=many", "", ""))
		}, utils.ErrCodeValidation, "Query is invalid"},
		{"yaml cannot be read", func(w http.ResponseWriter) {
			c.CreateBudget(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets", "application/yaml", "a: [unclosed"))
		}, utils.ErrCodeValidation, "Budget is invalid"},
		{"not a budget", func(w http.ResponseWriter) {
			c.CreateBudget(w, budgetRequestFor(http.MethodPost, "/orgs/wso2/budgets", "application/json", `{"unknown": 1}`))
		}, utils.ErrCodeValidation, "Budget is invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()

			tt.call(w)

			require.Equal(t, http.StatusBadRequest, w.Code)
			body := errorBody(t, w)
			assert.Equal(t, tt.wantCode, body.Code)
			assert.Equal(t, tt.wantMsg, body.Message)
			assert.Nil(t, body.Reason)
		})
	}
}
