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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// maxResourceNameLength is the gateway's limit on metadata.name.
const maxResourceNameLength = 253

// GatewayResourceSyncService receives the resources a gateway created through its own API. Budgets
// are the only kind: they are stored as gateway-origin budgets owned by that gateway, read-only in
// the control plane except for the fields only it owns.
type GatewayResourceSyncService interface {
	// Sync applies a push: deletions first, then the created or updated resources, then, for a
	// complete push, removal of the gateway's resources that were not listed. Each resource is
	// handled on its own and its outcome reported against its dpid. ouID is the organization of the
	// gateway's credential; a gateway of another organization is utils.ErrGatewayNotFound.
	Sync(ctx context.Context, gatewayID, ouID string, req models.GatewayResourcesRequest) (*models.GatewayResourcesResponse, error)
}

type gatewayResourceSyncService struct {
	gatewayRepo repositories.GatewayRepository
	budgetRepo  repositories.BudgetRepository
	orgHandle   OrgHandleLookup
}

// NewGatewayResourceSyncService creates a GatewayResourceSyncService.
func NewGatewayResourceSyncService(
	gatewayRepo repositories.GatewayRepository,
	budgetRepo repositories.BudgetRepository,
	orgHandle OrgHandleLookup,
) GatewayResourceSyncService {
	return &gatewayResourceSyncService{gatewayRepo: gatewayRepo, budgetRepo: budgetRepo, orgHandle: orgHandle}
}

// pushedResource is a pushed item with its kind and name read.
type pushedResource struct {
	item models.GatewayResourceItem
	name string
}

func (s *gatewayResourceSyncService) Sync(
	ctx context.Context, gatewayID, ouID string, req models.GatewayResourcesRequest,
) (*models.GatewayResourcesResponse, error) {
	gateway, err := s.gatewayRepo.GetByUUID(gatewayID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, utils.ErrGatewayNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load gateway %s: %w", gatewayID, err)
	}
	if gateway.OUID != ouID {
		return nil, utils.ErrGatewayNotFound
	}

	resp := &models.GatewayResourcesResponse{
		Total:     len(req.Resources) + len(req.Deleted),
		Resources: map[string]models.GatewayResourceResult{},
	}
	fail := func(dpid, reason string) {
		resp.Resources[dpid] = models.GatewayResourceResult{Status: models.GatewayResourceStatusFailed, Error: reason}
		resp.Failed++
	}
	synced := func(dpid, id string) {
		resp.Resources[dpid] = models.GatewayResourceResult{ID: id, Status: models.GatewayResourceStatusSynced}
		resp.Success++
	}

	// The gateway's organization handle, looked up once for the push and only when an item has the
	// annotation.
	var handle string
	handleOf := func() (string, error) {
		if handle == "" {
			h, err := s.orgHandle(ctx, ouID)
			if err != nil {
				return "", fmt.Errorf("failed to look up the handle of organization %s: %w", ouID, err)
			}
			handle = h
		}
		return handle, nil
	}

	deleted := readPushedResources(req.Deleted, fail)
	if len(deleted) > 0 {
		names := make([]string, 0, len(deleted))
		for _, r := range deleted {
			names = append(names, r.name)
		}
		if err := s.budgetRepo.DeleteForGateway(ctx, ouID, gateway.UUID, names); err != nil {
			return nil, fmt.Errorf("failed to delete budgets of gateway %s: %w", gatewayID, err)
		}
		for _, r := range deleted {
			synced(r.item.DPID, "")
		}
	}

	// Created or updated resources. A name listed twice is refused.
	listed := make([]string, 0, len(req.Resources))
	seen := map[string]bool{}
	for _, r := range readPushedResources(req.Resources, fail) {
		if seen[r.name] {
			fail(r.item.DPID, models.GatewayResourceErrDuplicateName)
			continue
		}
		seen[r.name] = true
		listed = append(listed, r.name)
		id, failure, err := s.saveBudget(ctx, gateway, r, handleOf)
		if err != nil {
			return nil, fmt.Errorf("failed to store budget %q of gateway %s: %w", r.name, gatewayID, err)
		}
		if failure != "" {
			fail(r.item.DPID, failure)
			continue
		}
		synced(r.item.DPID, id)
	}

	// A complete push lists everything the gateway created: the rest is gone.
	if req.Complete {
		if err := s.budgetRepo.DeleteForGatewayExcept(ctx, ouID, gateway.UUID, listed); err != nil {
			return nil, fmt.Errorf("failed to remove stale budgets of gateway %s: %w", gatewayID, err)
		}
	}
	return resp, nil
}

// readPushedResources checks each item's dpid, kind and name and reports the ones that fail.
func readPushedResources(items []models.GatewayResourceItem, fail func(dpid, reason string)) []pushedResource {
	out := make([]pushedResource, 0, len(items))
	for _, item := range items {
		var doc struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if item.DPID == "" || json.Unmarshal(item.Configuration, &doc) != nil {
			fail(item.DPID, models.GatewayResourceErrInvalid)
			continue
		}
		if doc.Kind != models.GatewayResourceKindBudget {
			fail(item.DPID, models.GatewayResourceErrUnsupportedKind)
			continue
		}
		name := strings.TrimSpace(doc.Metadata.Name)
		if name == "" || len(name) > maxResourceNameLength {
			fail(item.DPID, models.GatewayResourceErrInvalid)
			continue
		}
		out = append(out, pushedResource{item: item, name: name})
	}
	return out
}

// saveBudget stores one pushed Budget. It returns the control plane's ID for it, or the reason it
// failed. A failure that is not the document's (a database error) is err and stops the push.
func (s *gatewayResourceSyncService) saveBudget(
	ctx context.Context, gateway *models.Gateway, r pushedResource, org func() (string, error),
) (id, failure string, err error) {
	// The names budgets created here have, so every budget can be opened, edited and imported by name.
	if !budgetNamePattern.MatchString(r.name) {
		return "", models.GatewayResourceErrInvalid, nil
	}
	cfg, annotatedOrg, ok := pushedBudgetConfig(r.name, r.item.Configuration)
	if !ok {
		return "", models.GatewayResourceErrInvalid, nil
	}
	// The organization annotation, when sent, must be the gateway's own organization's handle; the
	// budget belongs to the gateway's organization either way.
	if annotatedOrg != "" {
		handle, err := org()
		if err != nil {
			return "", "", err
		}
		if annotatedOrg != handle {
			return "", models.GatewayResourceErrInvalid, nil
		}
	}
	gatewayID := gateway.UUID
	budget := &models.Budget{
		OUID: gateway.OUID, Name: r.name, Origin: models.BudgetOriginGateway, GatewayID: &gatewayID, Configuration: *cfg,
	}
	stored, err := s.budgetRepo.SaveForGateway(ctx, budget)
	if err != nil {
		return "", "", fmt.Errorf("failed to save budget: %w", err)
	}
	if !stored {
		return "", models.GatewayResourceErrBudgetAlreadyExists, nil
	}
	return budget.ID.String(), "", nil
}

// pushedBudgetConfig reads a pushed Budget kind into the stored model: its spec with the defaults
// the REST API fills in, and the organization its annotation names. A gateway's budget has no
// display name, so its name is shown. ok is false for a document that is not a Budget.
func pushedBudgetConfig(name string, raw json.RawMessage) (cfg *models.BudgetConfig, org string, ok bool) {
	var doc struct {
		Metadata struct {
			Labels      []string          `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec models.BudgetConfig `json:"spec"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", false
	}
	c := doc.Spec
	c.Labels = doc.Metadata.Labels
	if c.DisplayName == "" {
		c.DisplayName = name
	}
	if c.Status == "" {
		c.Status = models.BudgetStatusActive
	}
	if c.Filters == nil {
		c.Filters = []models.BudgetFilter{}
	}
	if c.Exemptions == nil {
		c.Exemptions = []models.BudgetExemption{}
	}
	return &c, strings.TrimSpace(doc.Metadata.Annotations[models.BudgetOrgAnnotation]), true
}
