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
	// SaveForGateway stores a budget a gateway pushed, matched by name: it updates the earlier
	// gateway-made budget of that name, whichever gateway made it, keeping its ID and the
	// fields the control plane owns (display name, description, warnings), or creates it.
	// budget.ID is set to the stored budget's ID. It reports false, storing nothing, when a
	// control-plane budget holds the name.
	SaveForGateway(ctx context.Context, budget *models.Budget) (bool, error)
	// DeleteGatewayBudgets deletes the organization's gateway-made budgets with the given names.
	DeleteGatewayBudgets(ctx context.Context, ouID string, names []string) error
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
	row := newBudgetRow(budget)
	inserted, err := insertIfAbsent(tx, &row)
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
		if err := r.db.WithContext(ctx).Model(&budgetRow{}).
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
		row := newBudgetRow(budget)
		inserted, err := insertIfAbsent(tx, &row)
		if err != nil {
			return fmt.Errorf("failed to create budget %q: %w", budget.Name, err)
		}
		if inserted {
			stored = true
			return nil
		}

		// The name is taken: update it if a gateway made it, whichever gateway. A control-plane
		// budget holding the name refuses it.
		var existing budgetRow
		err = tx.Where("ou_id = ? AND name = ?", budget.OUID, budget.Name).Take(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read budget %q: %w", budget.Name, err)
		}
		if existing.Origin != models.BudgetOriginGateway {
			return nil
		}
		// The gateway owns what it enforces; the control plane owns what gateways never get, so
		// its display name, description and warnings are kept.
		kept := existing.budget()
		budget.Configuration.DisplayName = kept.Configuration.DisplayName
		budget.Configuration.Description = kept.Configuration.Description
		budget.Configuration.Warnings = kept.Configuration.Warnings
		budget.ID, budget.CreatedAt = kept.ID, kept.CreatedAt
		if err := updateBudget(tx, budget); err != nil {
			return err
		}
		stored = true
		return nil
	})
	return stored, err
}

func (r *budgetRepository) DeleteGatewayBudgets(ctx context.Context, ouID string, names []string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for chunk := range slices.Chunk(names, maxInList) {
			if err := tx.Where("ou_id = ? AND origin = ? AND name IN ?",
				ouID, models.BudgetOriginGateway, chunk).Delete(&budgetRow{}).Error; err != nil {
				return fmt.Errorf("failed to delete gateway budgets: %w", err)
			}
		}
		return nil
	})
}

func (r *budgetRepository) Get(ctx context.Context, ouID, name string) (*models.Budget, error) {
	var row budgetRow
	err := r.db.WithContext(ctx).Where("ou_id = ? AND name = ?", ouID, name).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, utils.ErrBudgetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get budget %q: %w", name, err)
	}
	b := row.budget()
	return &b, nil
}

func (r *budgetRepository) Update(ctx context.Context, budget *models.Budget) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return updateBudget(tx, budget)
	})
}

// updateBudget replaces a budget's configuration columns and touches its updated_at in tx.
func updateBudget(tx *gorm.DB, budget *models.Budget) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	changed := *budget
	changed.UpdatedAt = now
	row := newBudgetRow(&changed)
	res := tx.Model(&budgetRow{}).Where("id = ? AND ou_id = ?", budget.ID, budget.OUID).
		Select(budgetConfigColumns).Updates(&row)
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
	res := r.db.WithContext(ctx).Where("ou_id = ? AND name = ?", ouID, name).Delete(&budgetRow{})
	if res.Error != nil {
		return fmt.Errorf("failed to delete budget %q: %w", name, res.Error)
	}
	if res.RowsAffected == 0 {
		return utils.ErrBudgetNotFound
	}
	return nil
}

func (r *budgetRepository) List(ctx context.Context, ouID string) ([]models.Budget, error) {
	var rows []budgetRow
	if err := r.db.WithContext(ctx).Where("ou_id = ?", ouID).Order("name").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list budgets: %w", err)
	}
	return budgetsFromRows(rows), nil
}

func (r *budgetRepository) ListForGateway(ctx context.Context, ouID string) ([]models.Budget, error) {
	var rows []budgetRow
	if err := r.db.WithContext(ctx).Where("ou_id = ? AND origin = ?", ouID, models.BudgetOriginControlPlane).
		Order("name").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list control-plane budgets: %w", err)
	}
	return budgetsFromRows(rows), nil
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
