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

import "encoding/json"

// Gateway websocket messages of the cost exchange (contract v2): the gateway sends cost.report, the
// control plane answers cost.ack on the same connection.
const (
	GatewayMessageCostReport = "cost.report"
	GatewayMessageCostAck    = "cost.ack"
)

// MaxCostReportRows is the most rows one cost.report batch may carry.
const MaxCostReportRows = 500

// MaxCostSourceLen is the most characters the source of a cost.report may have (a UUID is 36).
const MaxCostSourceLen = 64

// Statuses of a cost.ack.
const (
	CostAckApplied   = "applied"   // the batch was added to the totals and committed
	CostAckDuplicate = "duplicate" // (source, seq) was applied before; nothing was added
	CostAckRejected  = "rejected"  // a permanent whole-batch problem; the gateway drops the batch
)

// CostReportMessage is the payload of a cost.report message: the cost INCREMENTS since the previous
// acknowledged batch of Source, numbered by Seq (1, 2, 3, ... per source). Rows stay raw so that a
// bad row is skipped on its own and never rejects the batch.
type CostReportMessage struct {
	Source string            `json:"source"`
	Seq    uint64            `json:"seq"`
	Rows   []json.RawMessage `json:"rows"`
}

// CostAck is the payload of a cost.ack message. Applied and Skipped count rows; Reason is set for
// rejected only.
type CostAck struct {
	Source  string `json:"source"`
	Seq     uint64 `json:"seq"`
	Status  string `json:"status"`
	Applied int    `json:"applied"`
	Skipped int    `json:"skipped"`
	Reason  string `json:"reason,omitempty"`
}

// GatewayOutboundMessage is a typed message the control plane sends a gateway over its websocket.
type GatewayOutboundMessage struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}
