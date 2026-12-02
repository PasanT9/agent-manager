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
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/audit"
	"github.com/wso2/agent-manager/agent-manager-service/clients/clientmocks"
	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/spec"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

const (
	budgetOU  = "ou-wso2"
	budgetOrg = "wso2"
)

// recordingBudgetNotifier remembers what the service told the gateways.
type recordingBudgetNotifier struct {
	saved   []string // "created:<name>" or "updated:<name>"
	deleted []string
}

func (n *recordingBudgetNotifier) BudgetSaved(_ context.Context, b *models.Budget, created bool) {
	verb := "updated"
	if created {
		verb = "created"
	}
	n.saved = append(n.saved, verb+":"+b.Name)
}

func (n *recordingBudgetNotifier) BudgetDeleted(_ context.Context, b *models.Budget) {
	n.deleted = append(n.deleted, b.Name)
}

// budgetFixture is a budget service over an in-memory budget store, with the organization's
// projects, agents, LLM providers, API keys and event destinations the references can name.
type budgetFixture struct {
	svc      *budgetService
	notifier *recordingBudgetNotifier
	repo     *repomocks.BudgetRepositoryMock
	usage    *repomocks.BudgetUsageRepositoryMock
	oc       *clientmocks.OpenChoreoClientMock
	apiKeys  *repomocks.APIKeyRepositoryMock

	budgets   map[string]*models.Budget
	searches  []repositories.BudgetSearch // what the database was asked to search
	usageRows []models.BudgetUsage
	providers []string
	projects  []string
	agents    []string // project/agent
	envs      []string // environment handles
	keyNames  []string
	channels  []string
	// channelDefs gives a channel an availability other than the default, organization-wide.
	channelDefs map[string]models.EventDestination
}

// june is inside the week starting Monday 2026-06-01 and the month starting 2026-06-01.
var june = time.Date(2026, time.June, 3, 10, 30, 0, 0, time.UTC)

func newBudgetFixture(t *testing.T) *budgetFixture {
	t.Helper()
	f := &budgetFixture{
		notifier:  &recordingBudgetNotifier{},
		budgets:   map[string]*models.Budget{},
		providers: []string{"openai", "anthropic"},
		projects:  []string{"api-platform", "online-shop"},
		agents:    []string{"online-shop/returns-bot"},
		envs:      []string{"production", "staging"},
		keyNames:  []string{"ci-key"},
		channels:  []string{"platform-slack"},
	}
	f.repo = &repomocks.BudgetRepositoryMock{
		CreateForControlPlaneFunc: func(_ context.Context, b *models.Budget) error {
			if _, taken := f.budgets[b.Name]; taken {
				return &repositories.BudgetNameTakenError{Name: b.Name}
			}
			b.ID, b.CreatedAt, b.UpdatedAt = uuid.New(), june, june
			stored := *b
			f.budgets[b.Name] = &stored
			return nil
		},
		GetFunc: func(_ context.Context, _, name string) (*models.Budget, error) {
			b, ok := f.budgets[name]
			if !ok {
				return nil, utils.ErrBudgetNotFound
			}
			c := *b
			return &c, nil
		},
		UpdateFunc: func(_ context.Context, b *models.Budget) error {
			if _, ok := f.budgets[b.Name]; !ok {
				return utils.ErrBudgetNotFound
			}
			b.UpdatedAt = june.Add(time.Hour)
			stored := *b
			f.budgets[b.Name] = &stored
			return nil
		},
		DeleteFunc: func(_ context.Context, _, name string) error {
			if _, ok := f.budgets[name]; !ok {
				return utils.ErrBudgetNotFound
			}
			delete(f.budgets, name)
			return nil
		},
		ListFunc: func(context.Context, string) ([]models.Budget, error) {
			out := make([]models.Budget, 0, len(f.budgets))
			for _, b := range f.budgets {
				out = append(out, *b)
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
			return out, nil
		},
		// The database narrows a search; this store returns every budget, in the list's order, and
		// cuts the page asked for.
		SearchFunc: func(_ context.Context, _ string, search repositories.BudgetSearch) ([]models.Budget, int64, error) {
			f.searches = append(f.searches, search)
			out := make([]models.Budget, 0, len(f.budgets))
			for _, b := range f.budgets {
				out = append(out, *b)
			}
			sort.Slice(out, func(i, j int) bool {
				x, y := strings.ToLower(out[i].Configuration.DisplayName), strings.ToLower(out[j].Configuration.DisplayName)
				if x != y {
					return x < y
				}
				return out[i].Name < out[j].Name
			})
			total := int64(len(out))
			if search.Limit > 0 {
				start := min(search.Offset, len(out))
				out = out[start:min(start+search.Limit, len(out))]
			}
			return out, total, nil
		},
		TakenNamesFunc: func(_ context.Context, _ string, names []string) ([]string, error) {
			taken := []string{}
			for _, n := range names {
				if _, ok := f.budgets[n]; ok {
					taken = append(taken, n)
				}
			}
			return taken, nil
		},
		CreateManyForControlPlaneFunc: func(_ context.Context, creates, updates []*models.Budget) error {
			for _, b := range creates {
				if _, taken := f.budgets[b.Name]; taken {
					return &repositories.BudgetNameTakenError{Name: b.Name}
				}
			}
			for _, b := range creates {
				b.ID, b.CreatedAt, b.UpdatedAt = uuid.New(), june, june
				stored := *b
				f.budgets[b.Name] = &stored
			}
			for _, b := range updates {
				stored := *b
				f.budgets[b.Name] = &stored
			}
			return nil
		},
	}
	f.usage = &repomocks.BudgetUsageRepositoryMock{
		ForBudgetsFunc: func(_ context.Context, _ string, ids []uuid.UUID) ([]models.BudgetUsage, error) {
			out := []models.BudgetUsage{}
			for _, r := range f.usageRows {
				if slices.Contains(ids, r.BudgetID) {
					out = append(out, r)
				}
			}
			return out, nil
		},
	}
	providerRepo := &repomocks.LLMProviderRepositoryMock{
		ExistsFunc: func(handle, _ string) (bool, error) { return slices.Contains(f.providers, handle), nil },
	}
	f.apiKeys = &repomocks.APIKeyRepositoryMock{
		ListPermanentByArtifactKindsFunc: func(string, []string) ([]models.StoredAPIKey, error) {
			keys := []models.StoredAPIKey{}
			for _, n := range f.keyNames {
				keys = append(keys, models.StoredAPIKey{Name: n})
			}
			return keys, nil
		},
	}
	eventRepo := &repomocks.EventRepositoryMock{
		ListDestinationsFunc: func(context.Context, string) ([]models.EventDestination, error) {
			out := []models.EventDestination{}
			for _, n := range f.channels {
				d, ok := f.channelDefs[n]
				if !ok {
					d = models.EventDestination{Availability: models.DestinationAvailableOrg}
				}
				d.Name = n
				out = append(out, d)
			}
			return out, nil
		},
	}
	f.oc = &clientmocks.OpenChoreoClientMock{
		GetProjectFunc: func(_ context.Context, _, name string) (*models.ProjectResponse, error) {
			if !slices.Contains(f.projects, name) {
				return nil, fmt.Errorf("project %s: %w", name, utils.ErrProjectNotFound)
			}
			return &models.ProjectResponse{Name: name}, nil
		},
		GetEnvironmentFunc: func(_ context.Context, _, name string) (*models.EnvironmentResponse, error) {
			if !slices.Contains(f.envs, name) {
				return nil, fmt.Errorf("environment %s: %w", name, utils.ErrEnvironmentNotFound)
			}
			return &models.EnvironmentResponse{Name: name}, nil
		},
		GetComponentFunc: func(_ context.Context, _, project, name string) (*models.AgentResponse, error) {
			if !slices.Contains(f.agents, project+"/"+name) {
				return nil, fmt.Errorf("component %q: %w", name, utils.ErrNotFound)
			}
			return &models.AgentResponse{Name: name}, nil
		},
	}
	svc := NewBudgetService(f.repo, f.usage, providerRepo, f.apiKeys, eventRepo, f.oc, f.notifier)
	f.svc = svc.(*budgetService)
	f.svc.now = func() time.Time { return june }
	return f
}

// kindOf is the Budget kind a client sends for a request.
func kindOf(r budgetRequest) spec.Budget {
	return spec.Budget{
		ApiVersion: models.BudgetAPIVersion, Kind: models.BudgetKindName,
		Metadata: spec.BudgetMetadata{Name: r.Name, Labels: r.Labels},
		Spec: spec.BudgetSpec{
			DisplayName: r.DisplayName, Description: r.Description, Status: r.Status, Limit: r.Limit,
			Filters: r.Filters, Exemptions: r.Exemptions, Warnings: r.Warnings,
		},
	}
}

// seed stores a budget as if it had been created earlier.
func (f *budgetFixture) seed(t *testing.T, mutate func(r *budgetRequest)) *models.Budget {
	t.Helper()
	req := validRequest()
	if mutate != nil {
		mutate(&req)
	}
	cfg, errs := validateBudget(req)
	require.Empty(t, errs)
	b := &models.Budget{
		ID: uuid.New(), OUID: budgetOU, Name: req.Name, Origin: models.BudgetOriginControlPlane,
		Configuration: *cfg, CreatedBy: "admin-1", CreatedAt: june, UpdatedAt: june,
	}
	f.budgets[b.Name] = b
	return b
}

func TestBudgetService_Create(t *testing.T) {
	t.Run("stores the budget, tells gateways and answers with the kind", func(t *testing.T) {
		f := newBudgetFixture(t)
		rec := &recordingAuditor{}

		got, err := f.svc.Create(auditCtx(rec), budgetOU, budgetOrg, "admin-1", kindOf(validRequest()))

		require.NoError(t, err)
		assert.Equal(t, "api-platform-openai", got.Metadata.Name)
		assert.Equal(t, budgetOrg, (*got.Metadata.Annotations)[models.BudgetOrgAnnotation], "the response names the organization")
		assert.Equal(t, "controlPlane", got.Status.Origin)
		assert.Equal(t, "admin-1", *got.Status.CreatedBy)
		assert.Equal(t, "2026-06-01", got.Status.CurrentPeriod.PeriodStart)
		assert.Equal(t, "0.00", got.Status.CurrentPeriod.Spent, "a new budget has spent nothing")
		assert.Equal(t, []string{"created:api-platform-openai"}, f.notifier.saved)
		assert.Equal(t, []audit.Action{audit.ActionBudgetCreate}, rec.actions())
		assert.Equal(t, models.BudgetOriginControlPlane, f.budgets["api-platform-openai"].Origin)
	})

	t.Run("refuses a name that is taken, without telling gateways", func(t *testing.T) {
		f := newBudgetFixture(t)
		f.seed(t, nil)

		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(validRequest()))

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, utils.ErrCodeBudgetAlreadyExists, be.Code)
		assert.Equal(t, "Budget already exists", be.Message)
		assert.Equal(t, "name", be.Field)
		assert.ErrorIs(t, err, utils.ErrBudgetAlreadyExists)
		assert.Empty(t, f.notifier.saved)
	})

	t.Run("an invalid budget reaches no repository", func(t *testing.T) {
		f := newBudgetFixture(t)
		req := validRequest()
		req.Limit.Amount = "0"
		f.repo.CreateForControlPlaneFunc = nil // would panic

		_, err := f.svc.Create(context.Background(), budgetOU, budgetOrg, "admin-1", kindOf(req))

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, "limit.amount", be.Field)
	})

	t.Run("an org-id annotation for another organization is refused", func(t *testing.T) {
		f := newBudgetFixture(t)
		kind := kindOf(validRequest())
		kind.Metadata.Annotations = &map[string]string{models.BudgetOrgAnnotation: "acme"}

		_, err := f.svc.Create(context.Background(), budgetOU, budgetOrg, "admin-1", kind)

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, "metadata.annotations", be.Field)
		assert.Empty(t, f.budgets)
	})

	t.Run("a storage failure is not reported as a refusal", func(t *testing.T) {
		f := newBudgetFixture(t)
		boom := errors.New("connection reset")
		f.repo.CreateForControlPlaneFunc = func(context.Context, *models.Budget) error { return boom }

		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(validRequest()))

		require.ErrorIs(t, err, boom)
		var be *BudgetError
		assert.False(t, errors.As(err, &be))
		assert.Empty(t, f.notifier.saved)
	})
}

func TestBudgetService_CreateChecksReferences(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(r *budgetRequest)
		wantCode  string
		wantField string
	}{
		{"LLM provider", func(r *budgetRequest) { r.Filters[0].Id = ptr("mistral") }, utils.ErrCodeReferenceNotFound, "filters[0].id"},
		{"project", func(r *budgetRequest) { r.Filters[1].Id = ptr("payments") }, utils.ErrCodeReferenceNotFound, "filters[1].id"},
		{"agent", func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "agent", Id: ptr("refunds-bot"), Project: ptr("online-shop")}}
		}, utils.ErrCodeReferenceNotFound, "filters[0].id"},
		{"API key", func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "apiKey", Id: ptr("unknown-key")}}
		}, utils.ErrCodeReferenceNotFound, "filters[0].id"},
		{"exempt project", func(r *budgetRequest) {
			r.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr("payments")}}
		}, utils.ErrCodeReferenceNotFound, "exemptions[0].id"},
		{"warning channel", func(r *budgetRequest) {
			r.Warnings.Channels = []string{"platform-slack", "finance-webhook"}
		}, utils.ErrCodeChannelNotAvailable, "warnings.channels[1]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newBudgetFixture(t)
			req := validRequest()
			tt.mutate(&req)

			_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))

			var be *BudgetError
			require.ErrorAs(t, err, &be)
			assert.Equal(t, tt.wantCode, be.Code)
			assert.Equal(t, tt.wantField, be.Field)
			assert.Empty(t, f.budgets, "nothing is stored")
		})
	}

	t.Run("existing references pass", func(t *testing.T) {
		f := newBudgetFixture(t)
		req := validRequest()
		req.Filters = []spec.BudgetFilter{
			{Type: "llmProvider", Id: ptr("anthropic")},
			{Type: "agent", Id: ptr("returns-bot"), Project: ptr("online-shop")},
			{Type: "apiKey", Id: ptr("ci-key")},
		}
		req.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr("api-platform")}}

		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))

		require.NoError(t, err)
	})

	t.Run("a failing lookup is not reported as a missing reference", func(t *testing.T) {
		f := newBudgetFixture(t)
		boom := errors.New("OpenChoreo unavailable")
		f.oc.GetProjectFunc = func(context.Context, string, string) (*models.ProjectResponse, error) { return nil, boom }

		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(validRequest()))

		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, utils.ErrReferenceNotFound)
	})

	t.Run("an unreadable API key list is not reported as a missing key", func(t *testing.T) {
		f := newBudgetFixture(t)
		boom := errors.New("database down")
		f.apiKeys.ListPermanentByArtifactKindsFunc = func(string, []string) ([]models.StoredAPIKey, error) { return nil, boom }
		req := validRequest()
		req.Filters = []spec.BudgetFilter{{Type: "apiKey", Id: ptr("ci-key")}}

		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))

		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, utils.ErrReferenceNotFound)
	})
}

// channelFixture is a fixture whose channels have each availability: finance-slack is for the
// organization, platform-oncall for every project, shop-only and two-projects for the projects they
// list.
func channelFixture(t *testing.T) *budgetFixture {
	t.Helper()
	f := newBudgetFixture(t)
	f.projects = append(f.projects, "payments")
	f.agents = append(f.agents, "payments/refund-bot")
	f.channels = []string{"finance-slack", "platform-oncall", "shop-only", "two-projects"}
	f.channelDefs = map[string]models.EventDestination{
		"finance-slack":   {Availability: models.DestinationAvailableOrg},
		"platform-oncall": {Availability: models.DestinationAvailableAll},
		"shop-only":       {Availability: models.DestinationAvailableProjects, Projects: []string{"online-shop"}},
		"two-projects":    {Availability: models.DestinationAvailableProjects, Projects: []string{"online-shop", "payments"}},
	}
	return f
}

// The warning channels are checked against the budget's projects as amp-2.x does: a channel must be
// usable for every project the budget counts, and an organization-level budget may use only the
// channels available to all or to the organization.
func channelCases() []struct {
	name     string
	filters  []spec.BudgetFilter
	channels []string
	wantErr  string // "" accepted, else the wanted message
	field    string
} {
	shop := []spec.BudgetFilter{{Type: "project", Id: ptr("online-shop")}}
	both := []spec.BudgetFilter{{Type: "project", Id: ptr("online-shop")}, {Type: "project", Id: ptr("payments")}}
	agents := []spec.BudgetFilter{
		{Type: "agent", Id: ptr("returns-bot"), Project: ptr("online-shop")},
		{Type: "agent", Id: ptr("refund-bot"), Project: ptr("payments")},
	}
	return []struct {
		name     string
		filters  []spec.BudgetFilter
		channels []string
		wantErr  string
		field    string
	}{
		{"organization budget, organization channel", nil, []string{"finance-slack"}, "", ""},
		{"organization budget, all channel", nil, []string{"platform-oncall"}, "", ""},
		{
			"organization budget, project-only channel", nil,
			[]string{"finance-slack", "shop-only"},
			"Notification channel is not available", "warnings.channels[1]",
		},
		{
			"organization budget over a provider filter, project-only channel",
			[]spec.BudgetFilter{{Type: "llmProvider", Id: ptr("openai")}},
			[]string{"shop-only"},
			"Notification channel is not available", "warnings.channels[0]",
		},
		{"project budget, channel listing the project", shop, []string{"shop-only", "two-projects"}, "", ""},
		{
			"project budget, channel listing another project",
			[]spec.BudgetFilter{{Type: "project", Id: ptr("api-platform")}},
			[]string{"shop-only"},
			"Notification channel is not available", "warnings.channels[0]",
		},
		{"project budget, all and organization channels", shop, []string{"platform-oncall", "finance-slack"}, "", ""},
		{"two projects, channel listing both", both, []string{"two-projects"}, "", ""},
		{
			"two projects, channel listing only one", both,
			[]string{"platform-oncall", "shop-only"},
			"Notification channel is not available", "warnings.channels[1]",
		},
		{"agent filters, channel listing both projects", agents, []string{"two-projects"}, "", ""},
		{
			"agent filter's project, channel listing only one", agents,
			[]string{"shop-only"},
			"Notification channel is not available", "warnings.channels[0]",
		},
		{
			"project filters decide before the agent filters", append(append([]spec.BudgetFilter{}, shop...), agents[1]),
			[]string{"shop-only"},
			"", "",
		},
		{
			"missing channel", shop,
			[]string{"platform-oncall", "finance-webhook"},
			"Notification channel not found", "warnings.channels[1]",
		},
		{
			"missing channel on an organization budget", nil,
			[]string{"finance-webhook"},
			"Notification channel not found", "warnings.channels[0]",
		},
	}
}

func TestBudgetService_CreateChecksChannelsAgainstTheBudgetsProjects(t *testing.T) {
	for _, tt := range channelCases() {
		t.Run(tt.name, func(t *testing.T) {
			f := channelFixture(t)
			req := validRequest()
			req.Filters = tt.filters
			req.Warnings.Channels = tt.channels

			_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			var be *BudgetError
			require.ErrorAs(t, err, &be)
			assert.Equal(t, utils.ErrCodeChannelNotAvailable, be.Code)
			assert.Equal(t, tt.field, be.Field)
			assert.Equal(t, tt.wantErr, be.Message)
			assert.Empty(t, f.budgets, "nothing is stored")
		})
	}
}

// An update checks the channels against the stored budget's projects (its filters cannot change).
func TestBudgetService_UpdateChecksChannelsAgainstTheBudgetsProjects(t *testing.T) {
	for _, tt := range channelCases() {
		t.Run(tt.name, func(t *testing.T) {
			f := channelFixture(t)
			b := f.seed(t, func(r *budgetRequest) {
				r.Filters = tt.filters
				r.Warnings.Channels = []string{"finance-slack"}
			})

			_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, func() spec.Budget {
				k := *budgetAsKind(b, budgetOrg)
				k.Status = nil
				k.Spec.Warnings.Channels = tt.channels
				return k
			}())

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			var be *BudgetError
			require.ErrorAs(t, err, &be)
			assert.Equal(t, utils.ErrCodeChannelNotAvailable, be.Code)
			assert.Equal(t, tt.field, be.Field)
			assert.Equal(t, tt.wantErr, be.Message)
		})
	}
}

// API keys are checked wherever a budget names one: a filter and an exemption at create, an
// exemption at update (filters cannot change) and in an import. Keys are looked up by name among the
// permanent keys of the organization's LLM providers, LLM proxies and agent artifacts. A split by
// apiKey names no key, so it looks up none.
func TestBudgetService_APIKeysMustExistWhereverABudgetNamesOne(t *testing.T) {
	create := func(f *budgetFixture, mutate func(r *budgetRequest)) error {
		req := validRequest()
		mutate(&req)
		_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))
		return err
	}
	wantMissing := func(t *testing.T, err error, field string) {
		t.Helper()
		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, utils.ErrCodeReferenceNotFound, be.Code)
		assert.Equal(t, field, be.Field)
		assert.Equal(t, "Referenced API key not found", be.Message)
	}

	t.Run("create: filter", func(t *testing.T) {
		f := newBudgetFixture(t)
		wantMissing(t, create(f, func(r *budgetRequest) { r.Filters = []spec.BudgetFilter{{Type: "apiKey", Id: ptr("nope")}} }), "filters[0].id")
		assert.Empty(t, f.budgets)
	})
	t.Run("create: exemption", func(t *testing.T) {
		f := newBudgetFixture(t)
		wantMissing(t, create(f, func(r *budgetRequest) { r.Exemptions = []spec.BudgetExemption{{Type: "apiKey", Id: ptr("nope")}} }), "exemptions[0].id")
		assert.Empty(t, f.budgets)
	})
	t.Run("create: an existing key passes as filter and as exemption", func(t *testing.T) {
		f := newBudgetFixture(t)
		require.NoError(t, create(f, func(r *budgetRequest) {
			r.Filters = []spec.BudgetFilter{{Type: "apiKey", Id: ptr("ci-key")}}
			r.Exemptions = []spec.BudgetExemption{{Type: "apiKey", Id: ptr("ci-key")}}
		}))
	})
	t.Run("create: split by API key names no key and looks none up", func(t *testing.T) {
		f := newBudgetFixture(t)
		f.apiKeys.ListPermanentByArtifactKindsFunc = func(string, []string) ([]models.StoredAPIKey, error) {
			t.Fatal("a split by apiKey must not look up API keys")
			return nil, nil
		}
		require.NoError(t, create(f, func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "apiKey"} }))
	})
	t.Run("update: exemption", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		k := *budgetAsKind(b, budgetOrg)
		k.Status = nil
		k.Spec.Exemptions = []spec.BudgetExemption{{Type: "apiKey", Id: ptr("nope")}}

		_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, k)

		wantMissing(t, err, "exemptions[0].id")
	})
	t.Run("update: an existing key passes", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		k := *budgetAsKind(b, budgetOrg)
		k.Status = nil
		k.Spec.Exemptions = []spec.BudgetExemption{{Type: "apiKey", Id: ptr("ci-key")}}

		_, err := f.svc.Update(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, b.Name, k)

		require.NoError(t, err)
	})
}

func TestBudgetService_GetShowsSpendThisPeriodOnly(t *testing.T) {
	f := newBudgetFixture(t)
	b := f.seed(t, func(r *budgetRequest) { r.Limit.SplitBy = &spec.BudgetSplit{Type: "agent"}; r.Filters = nil })
	thisMonth := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	lastMonth := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	f.usageRows = []models.BudgetUsage{
		{BudgetID: b.ID, BudgetUsageID: uuid.New(), PeriodStart: thisMonth, Spent: "12.30", UnpricedRequests: 2},
		{BudgetID: b.ID, BudgetUsageID: uuid.New(), PeriodStart: thisMonth, Spent: "0.45", UnpricedRequests: 1},
		{BudgetID: b.ID, BudgetUsageID: uuid.New(), PeriodStart: lastMonth, Spent: "99.00", UnpricedRequests: 7},
		{BudgetID: uuid.New(), BudgetUsageID: uuid.New(), PeriodStart: thisMonth, Spent: "500.00"},
	}

	got, err := f.svc.Get(context.Background(), budgetOU, budgetOrg, b.Name)

	require.NoError(t, err)
	assert.Equal(t, "12.75", got.Status.CurrentPeriod.Spent, "sums the limits of this period, in exact decimals")
	assert.Equal(t, int32(3), got.Status.CurrentPeriod.UnpricedRequests)
}

func TestBudgetService_GetNotFound(t *testing.T) {
	f := newBudgetFixture(t)

	_, err := f.svc.Get(context.Background(), budgetOU, budgetOrg, "missing")

	assert.ErrorIs(t, err, utils.ErrBudgetNotFound)
	var be *BudgetError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, utils.ErrCodeBudgetNotFound, be.Code)
}

func TestBudgetPeriodStart(t *testing.T) {
	wednesday := time.Date(2026, time.June, 3, 23, 59, 0, 0, time.FixedZone("UTC-5", -5*3600)) // 04:59 UTC on Thursday
	assert.Equal(t, time.Date(2026, time.June, 4, 0, 0, 0, 0, time.UTC), budgetPeriodStart("day", wednesday), "periods are UTC")
	assert.Equal(t, time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), budgetPeriodStart("week", wednesday), "a week starts on Monday")
	sunday := time.Date(2026, time.June, 7, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), budgetPeriodStart("week", sunday))
	assert.Equal(t, time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), budgetPeriodStart("month", sunday))
}

func TestBudgetService_List(t *testing.T) {
	f := newBudgetFixture(t)
	f.seed(t, func(r *budgetRequest) { // project api-platform on openai
		r.Name, r.DisplayName, r.Labels = "api-platform-openai", ptr("API Platform on OpenAI"), []string{"finance", "ai"}
	})
	f.seed(t, func(r *budgetRequest) {
		r.Name, r.DisplayName, r.Labels = "shop-agent", ptr("online shop returns bot"), []string{"shop"}
		r.Filters = []spec.BudgetFilter{{Type: "agent", Id: ptr("returns-bot"), Project: ptr("online-shop")}}
		r.Status = ptr("inactive")
	})
	f.seed(t, func(r *budgetRequest) {
		r.Name, r.DisplayName, r.Labels = "shop-project", ptr("Online shop"), nil
		r.Filters = []spec.BudgetFilter{{Type: "project", Id: ptr("online-shop")}}
		r.Exemptions = []spec.BudgetExemption{{Type: "apiKey", Id: ptr("ci-key")}}
	})
	f.seed(t, func(r *budgetRequest) {
		r.Name, r.DisplayName, r.Labels, r.Filters = "org-ceiling", ptr("Organization ceiling"), nil, nil
	})
	names := func(l *spec.BudgetListResponse) []string {
		out := []string{}
		for _, b := range l.Budgets {
			out = append(out, b.Metadata.Name)
		}
		return out
	}
	list := func(t *testing.T, q BudgetListQuery) *spec.BudgetListResponse {
		t.Helper()
		got, err := f.svc.List(context.Background(), budgetOU, budgetOrg, q)
		require.NoError(t, err)
		return got
	}

	last := func() repositories.BudgetSearch { return f.searches[len(f.searches)-1] }

	// What each parameter matches, and the order, are the database's: TestBudgetList_OnTheDatabase.
	t.Run("asks the database to narrow, order and page", func(t *testing.T) {
		got := list(t, BudgetListQuery{
			Filters: []string{"llmProvider:openai", "agent:returns-bot"}, Labels: []string{"finance"},
			Search: "  CEILING ", Status: "inactive", Limit: 2, Offset: 1,
		})
		assert.Equal(t, repositories.BudgetSearch{
			Text: "ceiling", Status: "inactive", Labels: []string{"finance"},
			Naming: []repositories.BudgetRef{{Type: "llmProvider", ID: "openai"}, {Type: "agent", ID: "returns-bot"}},
			Limit:  2, Offset: 1,
		}, last())
		assert.Equal(t, int32(4), got.Total, "the database's count")
		assert.Equal(t, []string{"shop-project", "shop-agent"}, names(got), "the database's page")
	})

	t.Run("the page size defaults to 20", func(t *testing.T) {
		got := list(t, BudgetListQuery{})
		assert.Equal(t, repositories.BudgetSearch{Limit: 20}, last())
		assert.Equal(t, int32(20), got.Limit)
		assert.Len(t, got.Budgets, 4)
	})

	t.Run("an agent of a project is matched here, and paged after", func(t *testing.T) {
		got := list(t, BudgetListQuery{Filters: []string{"agent:online-shop/returns-bot", "apiKey:ci-key"}, Limit: 1, Offset: 1})
		assert.Equal(t, repositories.BudgetSearch{Naming: []repositories.BudgetRef{{Type: "apiKey", ID: "ci-key"}}}, last(),
			"the agent is not the database's, and neither are the pages then")
		assert.Equal(t, int32(2), got.Total, "the shop project's budget and the agent's")
		assert.Equal(t, []string{"shop-agent"}, names(got))
		assert.Equal(t, []string{"shop-project"}, names(list(t, BudgetListQuery{Filters: []string{"agent:online-shop/other-bot"}})))
	})

	t.Run("text no budget can hold is not asked for", func(t *testing.T) {
		asked := len(f.searches)
		for _, q := range []BudgetListQuery{{Search: "a\x00b"}, {Labels: []string{"\xff"}}, {Filters: []string{"project:a\x00b"}}} {
			assert.Empty(t, list(t, q).Budgets)
		}
		assert.Len(t, f.searches, asked)
	})

	t.Run("refuses bad parameters", func(t *testing.T) {
		for name, q := range map[string]BudgetListQuery{
			"limit too large":    {Limit: 101},
			"negative offset":    {Offset: -1},
			"filter without id":  {Filters: []string{"project:"}},
			"unknown filter":     {Filters: []string{"user:alice"}},
			"unknown status":     {Status: "paused"},
			"search too long":    {Search: string(make([]rune, 101))},
			"limit below one":    {Limit: -5},
			"filter without :":   {Filters: []string{"project"}},
			"filter type casing": {Filters: []string{"Project:x"}},
		} {
			_, err := f.svc.List(context.Background(), budgetOU, budgetOrg, q)
			var be *BudgetError
			require.ErrorAs(t, err, &be, name)
			assert.Equal(t, utils.ErrCodeValidation, be.Code, name)
		}
	})
}

func TestBudgetService_ListFailureIsReturned(t *testing.T) {
	f := newBudgetFixture(t)
	boom := errors.New("database down")
	f.repo.SearchFunc = func(context.Context, string, repositories.BudgetSearch) ([]models.Budget, int64, error) {
		return nil, 0, boom
	}

	_, err := f.svc.List(context.Background(), budgetOU, budgetOrg, BudgetListQuery{})

	assert.ErrorIs(t, err, boom)
}

func TestBudgetService_ListLimitReached(t *testing.T) {
	f := newBudgetFixture(t)
	thisMonth := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	spend := func(b *models.Budget, amount string) {
		f.usageRows = append(f.usageRows, models.BudgetUsage{BudgetID: b.ID, BudgetUsageID: uuid.New(), PeriodStart: thisMonth, Spent: amount})
	}
	blockAt90 := f.seed(t, func(r *budgetRequest) { r.Name, r.Limit.BlockAt = "blocks-at-90", ptr(int32(90)) }) // acts at 90.00
	spend(blockAt90, "90.00")
	belowPoint := f.seed(t, func(r *budgetRequest) { r.Name, r.Limit.BlockAt = "below-point", ptr(int32(90)) })
	spend(belowPoint, "89.99")
	allow := f.seed(t, func(r *budgetRequest) { r.Name, r.Limit.Action = "allow-counts", "allow" }) // acts at the full amount
	spend(allow, "99.99")
	allowReached := f.seed(t, func(r *budgetRequest) { r.Name, r.Limit.Action = "allow-reached", "allow" })
	spend(allowReached, "100.00")
	split := f.seed(t, func(r *budgetRequest) {
		r.Name, r.Limit.SplitBy, r.Filters = "split", &spec.BudgetSplit{Type: "agent"}, nil
	})
	spend(split, "5000.00")

	got, err := f.svc.List(context.Background(), budgetOU, budgetOrg, BudgetListQuery{Status: "limitReached", Limit: 1})

	require.NoError(t, err)
	assert.Equal(t, int32(2), got.Total, "block at its blockAt share, allow at the amount; a split budget never")
	require.Len(t, got.Budgets, 1)
	assert.Equal(t, "allow-reached", got.Budgets[0].Metadata.Name, "paged after sorting (equal display names: by name)")
}

func TestBudgetService_Update(t *testing.T) {
	edit := func(f *budgetFixture, b *models.Budget, mutate func(k *spec.Budget)) spec.Budget {
		k := *budgetAsKind(b, budgetOrg)
		k.Status = nil
		mutate(&k)
		return k
	}

	t.Run("replaces the editable fields and tells gateways", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		rec := &recordingAuditor{}
		k := edit(f, b, func(k *spec.Budget) {
			k.Spec.DisplayName = ptr("API Platform on OpenAI (2026)")
			k.Spec.Limit.Amount = "250.00"
			k.Spec.Limit.BlockAt = ptr(int32(90))
			k.Spec.Status = ptr("inactive")
			k.Spec.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr("online-shop")}}
			k.Spec.Warnings = &spec.BudgetWarnings{Thresholds: []int32{50}, Channels: []string{"platform-slack"}}
			k.Metadata.Labels = []string{"finance", "q2"}
		})

		got, err := f.svc.Update(auditCtx(rec), budgetOU, budgetOrg, b.Name, k)

		require.NoError(t, err)
		assert.Equal(t, "250.00", got.Spec.Limit.Amount)
		assert.Equal(t, "inactive", *got.Spec.Status)
		assert.Equal(t, []string{"finance", "q2"}, got.Metadata.Labels)
		assert.Equal(t, []string{"updated:" + b.Name}, f.notifier.saved)
		assert.Equal(t, []audit.Action{audit.ActionBudgetUpdate}, rec.actions())
		assert.Equal(t, "month", f.budgets[b.Name].Configuration.Limit.Period, "the fixed fields stay")
	})

	t.Run("fixed fields cannot change", func(t *testing.T) {
		tests := map[string]struct {
			mutate func(k *spec.Budget)
			field  string
		}{
			"period":     {func(k *spec.Budget) { k.Spec.Limit.Period = "week" }, "spec.limit.period"},
			"splitBy":    {func(k *spec.Budget) { k.Spec.Limit.SplitBy = &spec.BudgetSplit{Type: "agent"} }, "spec.limit.splitBy"},
			"a filter":   {func(k *spec.Budget) { k.Spec.Filters[1].Id = ptr("online-shop") }, "spec.filters"},
			"no filters": {func(k *spec.Budget) { k.Spec.Filters = nil }, "spec.filters"},
			"a new filter": {func(k *spec.Budget) {
				k.Spec.Filters = append(k.Spec.Filters, spec.BudgetFilter{Type: "apiKey", Id: ptr("ci-key")})
			}, "spec.filters"},
			"the name": {func(k *spec.Budget) { k.Metadata.Name = "renamed" }, "metadata.name"},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				f := newBudgetFixture(t)
				b := f.seed(t, nil)
				f.repo.UpdateFunc = nil // would panic

				_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, edit(f, b, tt.mutate))

				var be *BudgetError
				require.ErrorAs(t, err, &be)
				assert.Equal(t, utils.ErrCodeValidation, be.Code)
				assert.Equal(t, tt.field, be.Field)
			})
		}
	})

	t.Run("an unchanged resend with omitted filters equals none", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, func(r *budgetRequest) { r.Filters = nil })

		_, err := f.svc.Update(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, b.Name,
			edit(f, b, func(k *spec.Budget) { k.Spec.Filters = nil }))

		require.NoError(t, err)
	})

	t.Run("checks the references an update can change", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)

		_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, edit(f, b, func(k *spec.Budget) {
			k.Spec.Warnings.Channels = []string{"finance-webhook"}
		}))

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, utils.ErrCodeChannelNotAvailable, be.Code)
	})

	t.Run("a missing budget", func(t *testing.T) {
		f := newBudgetFixture(t)

		req := validRequest()
		req.Name = "missing"

		_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, "missing", kindOf(req))

		assert.ErrorIs(t, err, utils.ErrBudgetNotFound)
	})

	t.Run("an org-id annotation for another organization", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)

		_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, edit(f, b, func(k *spec.Budget) {
			k.Metadata.Annotations = &map[string]string{models.BudgetOrgAnnotation: "acme"}
		}))

		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, "metadata.annotations", be.Field)
	})
}

func TestBudgetService_UpdateOfAGatewayBudget(t *testing.T) {
	gatewayBudget := func(f *budgetFixture, t *testing.T) *models.Budget {
		b := f.seed(t, nil)
		b.Origin, b.CreatedBy = models.BudgetOriginGateway, ""
		return b
	}
	edit := func(b *models.Budget, mutate func(k *spec.Budget)) spec.Budget {
		k := *budgetAsKind(b, budgetOrg)
		k.Status = nil
		mutate(&k)
		return k
	}

	t.Run("the control plane's own fields change and gateways hear nothing", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := gatewayBudget(f, t)

		got, err := f.svc.Update(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, b.Name, edit(b, func(k *spec.Budget) {
			k.Spec.DisplayName = ptr("Pushed by gateway eu-1")
			k.Spec.Description = ptr("Created through the gateway API")
			k.Spec.Warnings = &spec.BudgetWarnings{Thresholds: []int32{90}, Channels: []string{"platform-slack"}}
			k.Metadata.Labels = []string{"imported"}
		}))

		require.NoError(t, err)
		assert.Equal(t, "Pushed by gateway eu-1", *got.Spec.DisplayName)
		assert.Equal(t, "gatewayApi", got.Status.Origin)
		assert.Empty(t, f.notifier.saved, "a gateway never gets the fields only the control plane has")
	})

	t.Run("what the gateway enforces is read-only", func(t *testing.T) {
		tests := map[string]func(k *spec.Budget){
			"amount":  func(k *spec.Budget) { k.Spec.Limit.Amount = "1.00" },
			"action":  func(k *spec.Budget) { k.Spec.Limit.Action, k.Spec.Limit.BlockAt = "allow", nil },
			"blockAt": func(k *spec.Budget) { k.Spec.Limit.BlockAt = ptr(int32(50)) },
			"status":  func(k *spec.Budget) { k.Spec.Status = ptr("inactive") },
			"exemption": func(k *spec.Budget) {
				k.Spec.Exemptions = []spec.BudgetExemption{{Type: "project", Id: ptr("online-shop")}}
			},
		}
		for name, mutate := range tests {
			t.Run(name, func(t *testing.T) {
				f := newBudgetFixture(t)
				b := gatewayBudget(f, t)

				_, err := f.svc.Update(context.Background(), budgetOU, budgetOrg, b.Name, edit(b, mutate))

				assert.ErrorIs(t, err, utils.ErrBudgetReadOnly)
				var be *BudgetError
				require.ErrorAs(t, err, &be)
				assert.Equal(t, utils.ErrCodeBudgetReadOnly, be.Code)
				assert.Equal(t, "Budget is read-only", be.Message)
			})
		}
	})
}

func TestBudgetService_Delete(t *testing.T) {
	t.Run("deletes, tells gateways and audits", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		rec := &recordingAuditor{}

		err := f.svc.Delete(auditCtx(rec), budgetOU, b.Name)

		require.NoError(t, err)
		assert.Empty(t, f.budgets)
		assert.Equal(t, []string{b.Name}, f.notifier.deleted)
		assert.Equal(t, []audit.Action{audit.ActionBudgetDelete}, rec.actions())
	})

	t.Run("a gateway's budget is deleted on the gateway", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		b.Origin = models.BudgetOriginGateway
		f.repo.DeleteFunc = nil // would panic

		err := f.svc.Delete(context.Background(), budgetOU, b.Name)

		assert.ErrorIs(t, err, utils.ErrBudgetReadOnly)
		assert.Empty(t, f.notifier.deleted)
	})

	t.Run("a missing budget", func(t *testing.T) {
		f := newBudgetFixture(t)

		assert.ErrorIs(t, f.svc.Delete(context.Background(), budgetOU, "missing"), utils.ErrBudgetNotFound)
	})

	t.Run("a budget that vanished between the read and the delete", func(t *testing.T) {
		f := newBudgetFixture(t)
		b := f.seed(t, nil)
		f.repo.DeleteFunc = func(context.Context, string, string) error { return utils.ErrBudgetNotFound }

		assert.ErrorIs(t, f.svc.Delete(auditCtx(&recordingAuditor{}), budgetOU, b.Name), utils.ErrBudgetNotFound)
		assert.Empty(t, f.notifier.deleted)
	})
}

func TestBudgetService_Usage(t *testing.T) {
	f := newBudgetFixture(t)
	b := f.seed(t, func(r *budgetRequest) { r.Limit.SplitBy, r.Filters = &spec.BudgetSplit{Type: "agent"}, nil })
	thisMonth := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	lastMonth := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	row := func(period time.Time, spent string, unpriced int64, project, agent string) models.BudgetUsage {
		return models.BudgetUsage{
			BudgetID: b.ID, BudgetUsageID: uuid.New(), PeriodStart: period, Spent: spent, UnpricedRequests: unpriced,
			Usage: map[string]string{"project": project, "agent": agent},
		}
	}
	f.usageRows = []models.BudgetUsage{
		row(thisMonth, "4.00", 0, "online-shop", "returns-bot"),
		row(thisMonth, "20.50", 3, "api-platform", "support-agent"),
		row(thisMonth, "4.00", 1, "api-platform", "billing-agent"),
		row(lastMonth, "80.00", 9, "online-shop", "stale-bot"), // reported last period: nothing this period
	}

	got, err := f.svc.Usage(context.Background(), budgetOU, b.Name, 0, 0)

	require.NoError(t, err)
	assert.Equal(t, "2026-06-01", got.PeriodStart)
	assert.Equal(t, int32(4), got.Total)
	order := []string{}
	for _, u := range got.Usages {
		order = append(order, u.Usage["agent"]+"="+u.Spent)
	}
	assert.Equal(t, []string{
		"support-agent=20.50",
		"billing-agent=4.00", // equal spend: by label, project first
		"returns-bot=4.00",
		"stale-bot=0.00",
	}, order, "highest spend first, ties by label; an earlier period counts as nothing")
	assert.Equal(t, int64(0), got.Usages[3].UnpricedRequests)

	page, err := f.svc.Usage(context.Background(), budgetOU, b.Name, 2, 3)
	require.NoError(t, err)
	assert.Len(t, page.Usages, 1)
	assert.Equal(t, int32(2), page.Limit)

	_, err = f.svc.Usage(context.Background(), budgetOU, "missing", 0, 0)
	assert.ErrorIs(t, err, utils.ErrBudgetNotFound)
	_, err = f.svc.Usage(context.Background(), budgetOU, b.Name, 101, 0)
	require.Error(t, err)
}

func TestBudgetService_ReferenceGuard(t *testing.T) {
	f := newBudgetFixture(t)
	f.seed(t, nil) // filters on openai, names platform-slack
	f.seed(t, func(r *budgetRequest) {
		r.Name, r.Filters, r.Warnings = "anthropic-only", []spec.BudgetFilter{{Type: "llmProvider", Id: ptr("anthropic")}}, nil
		r.Exemptions = []spec.BudgetExemption{{Type: "llmProvider", Id: ptr("openai")}} // an exemption does not count
	})

	onOpenAI, err := f.svc.BudgetsFilteringOnLLMProvider(context.Background(), budgetOU, "openai")
	require.NoError(t, err)
	assert.Equal(t, []string{"api-platform-openai"}, onOpenAI)

	onNothing, err := f.svc.BudgetsFilteringOnLLMProvider(context.Background(), budgetOU, "mistral")
	require.NoError(t, err)
	assert.Empty(t, onNothing)

	byChannel, err := f.svc.BudgetsNamingChannel(context.Background(), budgetOU, "platform-slack")
	require.NoError(t, err)
	assert.Equal(t, []string{"api-platform-openai"}, byChannel)

	boom := errors.New("database down")
	f.repo.ListFunc = func(context.Context, string) ([]models.Budget, error) { return nil, boom }
	_, err = f.svc.BudgetsNamingChannel(context.Background(), budgetOU, "platform-slack")
	assert.ErrorIs(t, err, boom)
}

func TestDescribeBudgets(t *testing.T) {
	assert.Equal(t, "a, b", describeBudgets([]string{"a", "b"}))
	assert.Equal(t, "a, b, c, d, e and 2 more", describeBudgets([]string{"a", "b", "c", "d", "e", "f", "g"}))
}

func TestNewBudgetService_NilNotifierSendsNothing(t *testing.T) {
	f := newBudgetFixture(t)
	svc := NewBudgetService(f.repo, f.usage, nil, nil, nil, f.oc, nil)
	req := validRequest()
	req.Filters, req.Warnings = nil, nil

	_, err := svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))

	require.NoError(t, err)
}

// A budget name with a NUL character in the path is a 400 validation error before the store is
// asked: PostgreSQL would fail the query.
func TestBudgetService_PathNameWithNULIsRefusedBeforeTheStore(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.GetFunc = func(context.Context, string, string) (*models.Budget, error) {
		t.Fatal("the store must not be asked for a name PostgreSQL rejects")
		return nil, utils.ErrBudgetNotFound
	}
	name := "a\x00b"
	ctx := auditCtx(&recordingAuditor{})
	_, getErr := f.svc.Get(ctx, budgetOU, budgetOrg, name)
	_, usageErr := f.svc.Usage(ctx, budgetOU, name, 0, 0)
	k := kindOf(validRequest())
	k.Metadata.Name = name // a body that repeats the path's name
	_, updateErr := f.svc.Update(ctx, budgetOU, budgetOrg, name, k)
	deleteErr := f.svc.Delete(ctx, budgetOU, name)

	for op, err := range map[string]error{"get": getErr, "usage": usageErr, "update": updateErr, "delete": deleteErr} {
		var be *BudgetError
		require.ErrorAs(t, err, &be, op)
		assert.Equal(t, utils.ErrCodeValidation, be.Code, op)
		assert.Equal(t, "budgetName", be.Field, op)
	}
}

func TestBudgetService_CreateAndUpdateWithNULTextAreValidationErrors(t *testing.T) {
	f := newBudgetFixture(t)
	f.repo.CreateForControlPlaneFunc = nil // would panic if reached
	req := validRequest()
	req.DisplayName = ptr("API\x00Platform")
	_, err := f.svc.Create(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, "admin-1", kindOf(req))
	var be *BudgetError
	require.ErrorAs(t, err, &be)
	assert.Equal(t, "displayName", be.Field)
	assert.Equal(t, utils.ErrCodeValidation, be.Code)

	b := f.seed(t, nil)
	k := kindOf(validRequest())
	k.Spec.Description = ptr("team\x00budget")
	_, err = f.svc.Update(auditCtx(&recordingAuditor{}), budgetOU, budgetOrg, b.Name, k)
	require.ErrorAs(t, err, &be)
	assert.Equal(t, "description", be.Field)
}

// An environment filter or exemption must name an environment of the organization; one that
// OpenChoreo cannot read is a failure, not a missing reference.
func TestBudgetService_EnvironmentReferences(t *testing.T) {
	ctx := auditCtx(&recordingAuditor{})

	t.Run("a known environment is accepted in a filter and an exemption", func(t *testing.T) {
		f := newBudgetFixture(t)
		req := validRequest()
		req.Filters = []spec.BudgetFilter{{Type: "environment", Id: ptr("production")}}
		req.Exemptions = []spec.BudgetExemption{{Type: "environment", Id: ptr("staging")}}

		_, err := f.svc.Create(ctx, budgetOU, budgetOrg, "admin-1", kindOf(req))

		require.NoError(t, err)
	})

	t.Run("an unknown environment is a missing reference", func(t *testing.T) {
		f := newBudgetFixture(t)
		req := validRequest()
		req.Filters = []spec.BudgetFilter{{Type: "environment", Id: ptr("qa")}}

		_, err := f.svc.Create(ctx, budgetOU, budgetOrg, "admin-1", kindOf(req))

		require.ErrorIs(t, err, utils.ErrReferenceNotFound)
		var be *BudgetError
		require.ErrorAs(t, err, &be)
		assert.Equal(t, "filters[0].id", be.Field)
	})

	t.Run("a failing lookup is not reported as a missing reference", func(t *testing.T) {
		f := newBudgetFixture(t)
		boom := errors.New("OpenChoreo unavailable")
		f.oc.GetEnvironmentFunc = func(context.Context, string, string) (*models.EnvironmentResponse, error) { return nil, boom }
		req := validRequest()
		req.Exemptions = []spec.BudgetExemption{{Type: "environment", Id: ptr("production")}}

		_, err := f.svc.Create(ctx, budgetOU, budgetOrg, "admin-1", kindOf(req))

		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, utils.ErrReferenceNotFound)
	})
}

func TestParseBudgetListFilters_Environment(t *testing.T) {
	got, err := parseBudgetListFilters([]string{"environment:production"})
	require.Nil(t, err)
	assert.Equal(t, []budgetListFilter{{typ: "environment", id: "production"}}, got)
}
