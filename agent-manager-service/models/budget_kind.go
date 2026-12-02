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

package models

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"gorm.io/gorm/schema"
)

// BudgetKindName is the kind of a budget document. Budgets are not artifacts: they are not deployed.
const BudgetKindName = "Budget"

// BudgetAPIVersion is the Budget kind's apiVersion.
const BudgetAPIVersion = "gateway.api-platform.choreolabs.com/v1"

// BudgetOrgAnnotation carries the organization handle in a Budget kind's metadata.
const BudgetOrgAnnotation = "gateway.api-platform.wso2.com/org-id"

// Budget statuses, limit periods, actions and consumer types.
const (
	BudgetStatusActive   = "active"
	BudgetStatusInactive = "inactive"

	BudgetPeriodDay   = "day"
	BudgetPeriodWeek  = "week"
	BudgetPeriodMonth = "month"

	BudgetActionBlock = "block"
	BudgetActionAllow = "allow"

	BudgetTypeLLMProvider = "llmProvider"
	BudgetTypeProject     = "project"
	BudgetTypeAgent       = "agent"
	BudgetTypeAPIKey      = "apiKey"
	BudgetTypeEnvironment = "environment"
	BudgetTypeAttribute   = "attribute"
)

// BudgetConfig is a budget's settings with defaults filled in: the spec of the Budget kind.
type BudgetConfig struct {
	DisplayName string            `json:"displayName,omitempty"`
	Description *string           `json:"description,omitempty"`
	Status      string            `json:"status"`
	Limit       BudgetLimit       `json:"limit"`
	Filters     []BudgetFilter    `json:"filters"`
	Exemptions  []BudgetExemption `json:"exemptions"`
	Warnings    *BudgetWarnings   `json:"warnings,omitempty"`
	// Labels are the kind's metadata.labels, kept beside the spec: words to organize and find
	// budgets. They are not in the spec's JSON, are stored under metadata, and never reach gateways.
	Labels []string `json:"-"`
}

// BudgetLimit is how much may be spent per period, what happens when it is used up, and what
// gets its own limit.
type BudgetLimit struct {
	Amount  string `json:"amount"`
	Period  string `json:"period"`
	Action  string `json:"action"`
	BlockAt *int32 `json:"blockAt,omitempty"`
	// SplitBy gives each value of a type its own limit; nil means one shared limit.
	SplitBy *BudgetSplit `json:"splitBy,omitempty"`
}

// BudgetSplit is what a budget gives separate limits to: each LLM provider, project, agent,
// API key, or value of an attribute expression.
type BudgetSplit struct {
	Type       string  `json:"type"`
	Expression *string `json:"expression,omitempty"`
}

// BudgetFilter selects the usage a budget counts. Filters of different types combine with AND,
// of one type with OR; none counts all LLM usage.
type BudgetFilter struct {
	Type string  `json:"type"`
	ID   *string `json:"id,omitempty"`
	// Project is an agent filter's project (agent names are unique only per project).
	Project    *string `json:"project,omitempty"`
	Expression *string `json:"expression,omitempty"`
}

// BudgetExemption is traffic a budget neither counts nor blocks.
type BudgetExemption struct {
	Type       string  `json:"type"`
	ID         *string `json:"id,omitempty"`
	Project    *string `json:"project,omitempty"`
	Expression *string `json:"expression,omitempty"`
}

// BudgetWarnings is when, and to which notification channels, a budget warns.
type BudgetWarnings struct {
	// Thresholds are percentages of the limit amount.
	Thresholds []int32 `json:"thresholds"`
	// Channels are names of the organization's event destinations.
	Channels []string `json:"channels"`
}

// BudgetDocument is a budget as stored: the Budget kind, named after the budget.
type BudgetDocument struct {
	APIVersion string                 `json:"apiVersion"`
	Kind       string                 `json:"kind"`
	Metadata   BudgetDocumentMetadata `json:"metadata"`
	Spec       BudgetConfig           `json:"spec"`
}

// BudgetDocumentMetadata names a stored budget.
type BudgetDocumentMetadata struct {
	Name   string   `json:"name"`
	Labels []string `json:"labels,omitempty"`
}

// NewBudgetDocument is the stored kind of the budget with that name and spec.
func NewBudgetDocument(name string, spec BudgetConfig) BudgetDocument {
	return BudgetDocument{
		APIVersion: BudgetAPIVersion,
		Kind:       BudgetKindName,
		Metadata:   BudgetDocumentMetadata{Name: name, Labels: spec.Labels},
		Spec:       spec,
	}
}

// BudgetKind is the Budget kind as REST and gateways exchange it. The control plane stores
// only its spec and labels (BudgetDocument); annotations are added when it is sent.
type BudgetKind struct {
	APIVersion string             `json:"apiVersion" yaml:"apiVersion"`
	Kind       string             `json:"kind" yaml:"kind"`
	Metadata   BudgetKindMetadata `json:"metadata" yaml:"metadata"`
	Spec       BudgetConfig       `json:"spec" yaml:"spec"`
}

// BudgetKindMetadata names the budget and, by annotation, its organization.
type BudgetKindMetadata struct {
	Name        string            `json:"name" yaml:"name"`
	Annotations map[string]string `json:"annotations,omitempty" yaml:"annotations,omitempty"`
}

func init() {
	schema.RegisterSerializer("budgetkind", budgetKindSerializer{})
}

// budgetKindSerializer stores a Budget's Configuration as the whole Budget kind, named after the
// budget's Name field, and reads the spec and labels back.
type budgetKindSerializer struct{}

func (budgetKindSerializer) Scan(ctx context.Context, field *schema.Field, dst reflect.Value, dbValue any) error {
	var raw []byte
	switch v := dbValue.(type) {
	case nil:
		return nil
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return fmt.Errorf("budget configuration: unsupported type %T", dbValue)
	}
	var doc BudgetDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("budget configuration: %w", err)
	}
	cfg := doc.Spec
	cfg.Labels = doc.Metadata.Labels
	return field.Set(ctx, dst, cfg)
}

func (budgetKindSerializer) Value(_ context.Context, _ *schema.Field, dst reflect.Value, fieldValue any) (any, error) {
	cfg, ok := fieldValue.(BudgetConfig)
	if !ok {
		return nil, fmt.Errorf("budget configuration: unsupported type %T", fieldValue)
	}
	for dst.Kind() == reflect.Pointer {
		dst = dst.Elem()
	}
	name := ""
	if dst.Kind() == reflect.Struct {
		name = dst.FieldByName("Name").String()
	}
	b, err := json.Marshal(NewBudgetDocument(name, cfg))
	if err != nil {
		return nil, fmt.Errorf("budget configuration: %w", err)
	}
	return string(b), nil
}
