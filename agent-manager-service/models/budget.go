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
	"slices"
	"time"

	"github.com/google/uuid"
)

// BudgetOrigin says who created a budget.
type BudgetOrigin string

const (
	// BudgetOriginControlPlane budgets are created and managed in the control plane.
	BudgetOriginControlPlane BudgetOrigin = "control_plane"
	// BudgetOriginGateway budgets were created by a gateway through its own API and are
	// pushed by it; they are read-only in the control plane except for the fields only it owns.
	BudgetOriginGateway BudgetOrigin = "gateway_api"
)

// API returns the origin as the REST API names it: controlPlane or gatewayApi.
func (o BudgetOrigin) API() string {
	if o == BudgetOriginGateway {
		return "gatewayApi"
	}
	return "controlPlane"
}

// Budget is a spend limit on LLM traffic, named by a handle that is unique in the
// organization. Configuration is the spec of the Budget kind, which is stored whole
// (see BudgetDocument) and from which the kind is built when it is sent out.
type Budget struct {
	ID        uuid.UUID    `gorm:"column:id;primaryKey"`
	OUID      string       `gorm:"column:ou_id;not null"`
	Name      string       `gorm:"column:name;not null"`
	Origin    BudgetOrigin `gorm:"column:origin;not null"`
	GatewayID *uuid.UUID   `gorm:"column:gateway_id"` // set for gateway budgets only
	// Configuration is the kind's spec; the column holds the whole Budget kind, named after Name.
	Configuration BudgetConfig `gorm:"column:configuration;type:jsonb;serializer:budgetkind;not null"`
	CreatedBy     string       `gorm:"column:created_by"`
	CreatedAt     time.Time    `gorm:"column:created_at;not null"`
	UpdatedAt     time.Time    `gorm:"column:updated_at;not null"`
}

// TableName returns the table name for the Budget model.
func (Budget) TableName() string { return "budgets" }

// BudgetChannelUsable reports whether a budget warning for project may be sent to the event
// destination d, as a module's notifications are: a destination available to all or to the
// organization always; one available to projects only for a project it lists. project is "" for a
// warning that belongs to no single project, which only the first two can receive.
func BudgetChannelUsable(d *EventDestination, project string) bool {
	switch d.Availability {
	case DestinationAvailableAll, DestinationAvailableOrg:
		return true
	case DestinationAvailableProjects:
		return project != "" && slices.Contains(d.Projects, project)
	default:
		return false
	}
}

// BudgetProjects are the projects a budget counts, if any, in the order listed: those its project
// filters name, else those its agent filters' projects are. Empty when it counts projects without
// naming them, which makes it an organization-level budget.
func BudgetProjects(cfg *BudgetConfig) []string {
	var projects, agentProjects []string
	add := func(list []string, p string) []string {
		if slices.Contains(list, p) {
			return list
		}
		return append(list, p)
	}
	for _, f := range cfg.Filters {
		switch {
		case f.Type == BudgetTypeProject && f.ID != nil:
			projects = add(projects, *f.ID)
		case f.Type == BudgetTypeAgent && f.Project != nil:
			agentProjects = add(agentProjects, *f.Project)
		}
	}
	if len(projects) > 0 {
		return projects
	}
	return agentProjects
}

// BudgetProject is the one project a budget counts, or "" when it names none or several (a warning
// for it then belongs to no one project).
func BudgetProject(cfg *BudgetConfig) string {
	if projects := BudgetProjects(cfg); len(projects) == 1 {
		return projects[0]
	}
	return ""
}
