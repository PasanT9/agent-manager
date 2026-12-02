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
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/repositories/repomocks"
	"github.com/wso2/agent-manager/agent-manager-service/services/eventdestinations"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// stubBudgetGuard answers which budgets name a resource.
type stubBudgetGuard struct {
	onProvider map[string][]string
	onChannel  map[string][]string
	err        error
}

func (g *stubBudgetGuard) BudgetsFilteringOnLLMProvider(_ context.Context, _, handle string) ([]string, error) {
	return g.onProvider[handle], g.err
}

func (g *stubBudgetGuard) BudgetsNamingChannel(_ context.Context, _, name string) ([]string, error) {
	return g.onChannel[name], g.err
}

func TestLLMProviderService_DeleteRefusedWhileBudgetsFilterOnIt(t *testing.T) {
	provider := &models.LLMProvider{
		UUID:          uuid.New(),
		Configuration: models.LLMProviderConfig{Handle: "openai"},
	}
	// MarkDeleting is not set: the refusal must come before the provider is claimed for deletion.
	repo := &repomocks.LLMProviderRepositoryMock{
		GetByHandleFunc: func(string, string) (*models.LLMProvider, error) { return provider, nil },
	}
	guard := &stubBudgetGuard{onProvider: map[string][]string{"openai": {"api-platform-openai", "org-ceiling"}}}
	svc := NewLLMProviderService(nil, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, guard)

	err := svc.Delete(context.Background(), "openai", "ou-wso2", nil)

	require.ErrorIs(t, err, utils.ErrLLMProviderUsedByBudgets)
	assert.Contains(t, err.Error(), "api-platform-openai, org-ceiling", "the error names the budgets")
	assert.Empty(t, repo.MarkDeletingCalls())
}

func TestLLMProviderService_DeleteAsksBudgetsAboutTheProvidersHandle(t *testing.T) {
	provider := &models.LLMProvider{
		UUID:          uuid.New(),
		Configuration: models.LLMProviderConfig{Handle: "config-handle"},
		Artifact:      &models.Artifact{Handle: "openai"},
	}
	repo := &repomocks.LLMProviderRepositoryMock{
		GetByUUIDFunc: func(string, string) (*models.LLMProvider, error) { return provider, nil },
	}
	guard := &stubBudgetGuard{onProvider: map[string][]string{"openai": {"org-ceiling"}}}
	svc := NewLLMProviderService(nil, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, guard)

	// A provider may be addressed by UUID; budgets name it by handle.
	err := svc.Delete(context.Background(), provider.UUID.String(), "ou-wso2", nil)

	require.ErrorIs(t, err, utils.ErrLLMProviderUsedByBudgets)
}

func TestLLMProviderService_DeleteDoesNotMaskABudgetLookupFailure(t *testing.T) {
	provider := &models.LLMProvider{UUID: uuid.New(), Configuration: models.LLMProviderConfig{Handle: "openai"}}
	repo := &repomocks.LLMProviderRepositoryMock{
		GetByHandleFunc: func(string, string) (*models.LLMProvider, error) { return provider, nil },
	}
	boom := errors.New("database down")
	svc := NewLLMProviderService(nil, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &stubBudgetGuard{err: boom})

	err := svc.Delete(context.Background(), "openai", "ou-wso2", nil)

	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, utils.ErrLLMProviderUsedByBudgets)
	assert.Empty(t, repo.MarkDeletingCalls())
}

func newGuardedDestinationService(guard BudgetReferenceGuard) (EventDestinationService, *memEventStore) {
	store := newMemEventStore()
	svc := NewEventDestinationService(store.mock(), eventdestinations.NewRegistry(&fakeDestinationDriver{}), testEventKey,
		slog.New(slog.DiscardHandler), guard)
	return svc, store
}

func TestEventDestinationService_RenameAndDeleteRefusedWhileBudgetsNameIt(t *testing.T) {
	guard := &stubBudgetGuard{onChannel: map[string][]string{"Ops channel": {"api-platform-openai"}}}
	svc, store := newGuardedDestinationService(guard)
	ctx := auditCtx(&recordingAuditor{})
	d, _, err := svc.Create(ctx, "ou-1", validDestinationInput()) // named "Ops channel"
	require.NoError(t, err)

	t.Run("renaming is refused and names the budgets", func(t *testing.T) {
		in := validDestinationInput()
		in.Name = "Platform ops"

		_, err := svc.Update(ctx, "ou-1", d.ID, in)

		require.ErrorIs(t, err, utils.ErrEventDestinationInUse)
		assert.Contains(t, err.Error(), "renaming it")
		assert.Contains(t, err.Error(), "api-platform-openai")
		assert.Equal(t, "Ops channel", store.destinations[d.ID].Name, "the name is unchanged")
	})

	t.Run("other changes are allowed", func(t *testing.T) {
		in := validDestinationInput()
		in.Description = "Pages the platform team"

		updated, err := svc.Update(ctx, "ou-1", d.ID, in)

		require.NoError(t, err)
		assert.Equal(t, "Pages the platform team", updated.Description)
	})

	t.Run("deleting is refused", func(t *testing.T) {
		err := svc.Delete(ctx, "ou-1", d.ID)

		require.ErrorIs(t, err, utils.ErrEventDestinationInUse)
		assert.Contains(t, err.Error(), "deleting it")
		assert.Contains(t, store.destinations, d.ID)
	})
}

func TestEventDestinationService_BudgetsNotNamingItDoNotBlock(t *testing.T) {
	svc, store := newGuardedDestinationService(&stubBudgetGuard{})
	ctx := auditCtx(&recordingAuditor{})
	d, _, err := svc.Create(ctx, "ou-1", validDestinationInput())
	require.NoError(t, err)

	in := validDestinationInput()
	in.Name = "Platform ops"
	_, err = svc.Update(ctx, "ou-1", d.ID, in)
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, "ou-1", d.ID))
	assert.Empty(t, store.destinations)
}

func TestEventDestinationService_GuardFailureIsNotAConflict(t *testing.T) {
	boom := errors.New("database down")
	svc, _ := newGuardedDestinationService(&stubBudgetGuard{err: boom})
	ctx := auditCtx(&recordingAuditor{})
	d, _, err := svc.Create(ctx, "ou-1", validDestinationInput())
	require.NoError(t, err)

	err = svc.Delete(ctx, "ou-1", d.ID)

	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, utils.ErrEventDestinationInUse)
}
