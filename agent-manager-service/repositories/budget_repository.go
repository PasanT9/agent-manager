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

package repositories

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/wso2/agent-manager/agent-manager-service/models"
	"github.com/wso2/agent-manager/agent-manager-service/utils"
)

// BudgetRepository stores budgets, whoever created them: the control plane, or a gateway through
// its own API. Names are unique in the organization.
//
//go:generate moq -rm -fmt goimports -skip-ensure -pkg repomocks -out repomocks/budget_repository_mock.go . BudgetRepository:BudgetRepositoryMock
type BudgetRepository interface {
	// CreateForControlPlane creates a control-plane budget. budget.ID is set when nil, and the
	// timestamps are filled in. It returns utils.ErrBudgetAlreadyExists when another budget of the
	// organization holds the name.
	CreateForControlPlane(ctx context.Context, budget *models.Budget) error
	// CreateManyForControlPlane creates control-plane budgets and updates stored ones in one
	// transaction, all or none. When a name is held by another budget nothing is saved and the
	// error is a *BudgetNameTakenError naming it.
	CreateManyForControlPlane(ctx context.Context, creates []*models.Budget, updates []*models.Budget) error
	// TakenNames returns which of names a budget of the organization holds.
	TakenNames(ctx context.Context, ouID string, names []string) ([]string, error)
	// SaveForGateway stores a budget a gateway pushed, matched by name: it updates the gateway's
	// earlier copy, keeping its ID and the fields the control plane owns (display name,
	// description, warnings), or creates it. budget.ID is set to the stored budget's ID. It reports
	// false, storing nothing, when another budget (a control-plane one or another gateway's) holds
	// the name.
	SaveForGateway(ctx context.Context, budget *models.Budget) (bool, error)
	// DeleteForGateway deletes the gateway's budgets with the given names.
	DeleteForGateway(ctx context.Context, ouID string, gatewayID uuid.UUID, names []string) error
	// DeleteForGatewayExcept deletes the gateway's budgets whose name is not in keep.
	DeleteForGatewayExcept(ctx context.Context, ouID string, gatewayID uuid.UUID, keep []string) error
	// Get returns the organization's budget named name, or utils.ErrBudgetNotFound.
	Get(ctx context.Context, ouID, name string) (*models.Budget, error)
	// Update replaces a budget's configuration and touches its updated_at. It returns
	// utils.ErrBudgetNotFound when the budget is gone.
	Update(ctx context.Context, budget *models.Budget) error
	// Delete deletes the organization's budget named name, or returns utils.ErrBudgetNotFound.
	Delete(ctx context.Context, ouID, name string) error
	// List returns the organization's budgets of every origin, ordered by name.
	List(ctx context.Context, ouID string) ([]models.Budget, error)
	// ListForGateway returns the organization's control-plane budgets, ordered by name.
	ListForGateway(ctx context.Context, ouID string) ([]models.Budget, error)
}

type budgetRepository struct {
	db *gorm.DB
}

// NewBudgetRepository creates a BudgetRepository.
func NewBudgetRepository(db *gorm.DB) BudgetRepository {
	return &budgetRepository{db: db}
}

// BudgetNameTakenError is a budget name another budget of the organization holds.
type BudgetNameTakenError struct{ Name string }

func (e *BudgetNameTakenError) Error() string { return fmt.Sprintf("budget name %q is taken", e.Name) }

// Unwrap makes it utils.ErrBudgetAlreadyExists.
func (e *BudgetNameTakenError) Unwrap() error { return utils.ErrBudgetAlreadyExists }

func (r *budgetRepository) CreateForControlPlane(ctx context.Context, budget *models.Budget) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return createBudget(tx, budget)
	})
}

func (r *budgetRepository) CreateManyForControlPlane(ctx context.Context, creates []*models.Budget, updates []*models.Budget) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, b := range creates {
			if err := createBudget(tx, b); err != nil {
				return err
			}
		}
		for _, b := range updates {
			if err := updateBudget(tx, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// createBudget inserts a budget unless its name is taken in the organization.
func createBudget(tx *gorm.DB, budget *models.Budget) error {
	if budget.ID == uuid.Nil {
		id, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("failed to generate a budget id: %w", err)
		}
		budget.ID = id
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	budget.CreatedAt, budget.UpdatedAt = now, now
	inserted, err := insertIfAbsent(tx, budget)
	if err != nil {
		return fmt.Errorf("failed to create budget %q: %w", budget.Name, err)
	}
	if !inserted {
		return &BudgetNameTakenError{Name: budget.Name}
	}
	return nil
}

func (r *budgetRepository) TakenNames(ctx context.Context, ouID string, names []string) ([]string, error) {
	taken := []string{}
	for chunk := range slices.Chunk(names, maxInList) {
		var found []string
		if err := r.db.WithContext(ctx).Model(&models.Budget{}).
			Where("ou_id = ? AND name IN ?", ouID, chunk).Pluck("name", &found).Error; err != nil {
			return nil, fmt.Errorf("failed to check budget names: %w", err)
		}
		taken = append(taken, found...)
	}
	return taken, nil
}

func (r *budgetRepository) SaveForGateway(ctx context.Context, budget *models.Budget) (bool, error) {
	stored := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		stored = false
		if budget.ID == uuid.Nil {
			id, err := uuid.NewV7()
			if err != nil {
				return fmt.Errorf("failed to generate a budget id: %w", err)
			}
			budget.ID = id
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		budget.CreatedAt, budget.UpdatedAt = now, now
		inserted, err := insertIfAbsent(tx, budget)
		if err != nil {
			return fmt.Errorf("failed to create budget %q: %w", budget.Name, err)
		}
		if inserted {
			stored = true
			return nil
		}

		// The name is taken: update it only if it is this gateway's budget.
		var existing models.Budget
		err = tx.Where("ou_id = ? AND name = ?", budget.OUID, budget.Name).Take(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read budget %q: %w", budget.Name, err)
		}
		if existing.Origin != models.BudgetOriginGateway || existing.GatewayID == nil ||
			budget.GatewayID == nil || *existing.GatewayID != *budget.GatewayID {
			return nil
		}
		// The gateway owns what it enforces; the control plane owns what gateways never get, so
		// its display name, description and warnings are kept.
		budget.Configuration.DisplayName = existing.Configuration.DisplayName
		budget.Configuration.Description = existing.Configuration.Description
		budget.Configuration.Warnings = existing.Configuration.Warnings
		budget.ID, budget.CreatedAt = existing.ID, existing.CreatedAt
		if err := updateBudget(tx, budget); err != nil {
			return err
		}
		stored = true
		return nil
	})
	return stored, err
}

func (r *budgetRepository) DeleteForGateway(ctx context.Context, ouID string, gatewayID uuid.UUID, names []string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for chunk := range slices.Chunk(names, maxInList) {
			if err := tx.Where("ou_id = ? AND origin = ? AND gateway_id = ? AND name IN ?",
				ouID, models.BudgetOriginGateway, gatewayID, chunk).Delete(&models.Budget{}).Error; err != nil {
				return fmt.Errorf("failed to delete gateway budgets: %w", err)
			}
		}
		return nil
	})
}

func (r *budgetRepository) DeleteForGatewayExcept(ctx context.Context, ouID string, gatewayID uuid.UUID, keep []string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A NOT IN list of any length would hit the parameter limit, so the stale IDs are found
		// here and deleted in chunks.
		var current []struct {
			ID   uuid.UUID
			Name string
		}
		if err := tx.Model(&models.Budget{}).Select("id, name").
			Where("ou_id = ? AND origin = ? AND gateway_id = ?", ouID, models.BudgetOriginGateway, gatewayID).
			Scan(&current).Error; err != nil {
			return fmt.Errorf("failed to list gateway budgets: %w", err)
		}
		stale := make([]uuid.UUID, 0, len(current))
		for _, c := range current {
			if !slices.Contains(keep, c.Name) {
				stale = append(stale, c.ID)
			}
		}
		for chunk := range slices.Chunk(stale, maxInList) {
			if err := tx.Where("ou_id = ? AND id IN ?", ouID, chunk).Delete(&models.Budget{}).Error; err != nil {
				return fmt.Errorf("failed to delete gateway budgets: %w", err)
			}
		}
		return nil
	})
}

func (r *budgetRepository) Get(ctx context.Context, ouID, name string) (*models.Budget, error) {
	var b models.Budget
	err := r.db.WithContext(ctx).Where("ou_id = ? AND name = ?", ouID, name).Take(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, utils.ErrBudgetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get budget %q: %w", name, err)
	}
	return &b, nil
}

func (r *budgetRepository) Update(ctx context.Context, budget *models.Budget) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return updateBudget(tx, budget)
	})
}

// updateBudget replaces a budget's configuration and touches its updated_at in tx.
func updateBudget(tx *gorm.DB, budget *models.Budget) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	// The serializer stores the whole kind, named after budget.Name.
	changed := *budget
	changed.UpdatedAt = now
	res := tx.Model(&models.Budget{}).Where("id = ? AND ou_id = ?", budget.ID, budget.OUID).
		Select("configuration", "updated_at").Updates(&changed)
	if res.Error != nil {
		return fmt.Errorf("failed to update budget %q: %w", budget.Name, res.Error)
	}
	if res.RowsAffected == 0 {
		return utils.ErrBudgetNotFound
	}
	budget.UpdatedAt = now
	return nil
}

func (r *budgetRepository) Delete(ctx context.Context, ouID, name string) error {
	res := r.db.WithContext(ctx).Where("ou_id = ? AND name = ?", ouID, name).Delete(&models.Budget{})
	if res.Error != nil {
		return fmt.Errorf("failed to delete budget %q: %w", name, res.Error)
	}
	if res.RowsAffected == 0 {
		return utils.ErrBudgetNotFound
	}
	return nil
}

func (r *budgetRepository) List(ctx context.Context, ouID string) ([]models.Budget, error) {
	rows := []models.Budget{}
	if err := r.db.WithContext(ctx).Where("ou_id = ?", ouID).Order("name").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list budgets: %w", err)
	}
	return rows, nil
}

func (r *budgetRepository) ListForGateway(ctx context.Context, ouID string) ([]models.Budget, error) {
	rows := []models.Budget{}
	if err := r.db.WithContext(ctx).Where("ou_id = ? AND origin = ?", ouID, models.BudgetOriginControlPlane).
		Order("name").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list control-plane budgets: %w", err)
	}
	return rows, nil
}

// maxInList bounds the values of one IN list, well under PostgreSQL's 65535 bind parameters.
const maxInList = 1000

// onConflictDoNothing makes an insert skip rows whose key or unique name exists, without an error.
var onConflictDoNothing = clause.OnConflict{DoNothing: true}

// insertIfAbsent inserts value (a struct pointer) and reports whether it did: a row whose key or
// unique name exists already is not an error, it reports false and writes nothing.
func insertIfAbsent(tx *gorm.DB, value any) (bool, error) {
	res := tx.Clauses(onConflictDoNothing).Create(value)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
