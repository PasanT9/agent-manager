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
	"encoding/json"
	"time"
)

// A gateway pushes the resources it created through its own API (kinds that are not
// deployable artifacts) the way it pushes its artifacts: one item after each create or update, a
// deletion when one is deleted, and its complete list on connect. A resource is matched by its
// kind and name, and the control plane gives it its own ID.

// GatewayResourceKindBudget is the only kind a gateway pushes today.
const GatewayResourceKindBudget = BudgetKindName

// Outcomes of one resource in a push.
const (
	GatewayResourceStatusSynced = "synced"
	GatewayResourceStatusFailed = "failed"
)

// Reasons a resource of a push fails.
const (
	// GatewayResourceErrInvalid: no dpid, a document that is not JSON or has no usable name, a
	// name a budget cannot have, or an organization annotation that is not the gateway's.
	GatewayResourceErrInvalid = "INVALID_RESOURCE"
	// GatewayResourceErrUnsupportedKind: a kind other than Budget.
	GatewayResourceErrUnsupportedKind = "UNSUPPORTED_KIND"
	// GatewayResourceErrDuplicateName: the same kind and name twice in one push.
	GatewayResourceErrDuplicateName = "DUPLICATE_NAME"
	// GatewayResourceErrBudgetAlreadyExists: the name is held by a control-plane budget, by
	// another gateway's budget, or by another kind.
	GatewayResourceErrBudgetAlreadyExists = "BUDGET_ALREADY_EXISTS"
)

// GatewayResourceItem is one resource of a push: the document as the gateway stores it (its kind
// is configuration.kind), keyed by the gateway's own ID for it.
type GatewayResourceItem struct {
	DPID          string          `json:"dpid"`
	Configuration json.RawMessage `json:"configuration"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

// GatewayResourcesRequest is the body of POST /api/internal/v1/gateways/{gatewayId}/resources.
// Resources are created or updated and Deleted removed. Complete says Resources lists everything
// the gateway created, so the rest of its resources are removed too.
type GatewayResourcesRequest struct {
	Complete  bool                  `json:"complete"`
	Resources []GatewayResourceItem `json:"resources"`
	Deleted   []GatewayResourceItem `json:"deleted"`
}

// GatewayResourceResult is the outcome of one resource; ID is the control plane's ID for it once
// it is stored.
type GatewayResourceResult struct {
	ID     string `json:"id,omitempty"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// GatewayResourcesResponse holds a result per resource, keyed by its dpid, with counts.
type GatewayResourcesResponse struct {
	Total     int                              `json:"total"`
	Success   int                              `json:"success"`
	Failed    int                              `json:"failed"`
	Resources map[string]GatewayResourceResult `json:"resources"`
}
