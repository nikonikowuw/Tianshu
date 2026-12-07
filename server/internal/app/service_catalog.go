package app

import (
	"context"
	"fmt"

	"tianshu/internal/modules/access"
	"tianshu/internal/modules/navigation"
	"tianshu/internal/platform/database"
)

// syncStartupCatalogs keeps permission seeding and dependent menu seeding atomic.
// SyncCatalog takes the advisory transaction lock, held until this outer transaction ends.
func syncStartupCatalogs(ctx context.Context, tx *database.TxManager, rbac *access.Service, menus *navigation.Service) error {
	if tx == nil {
		return fmt.Errorf("sync startup catalogs: no transaction manager")
	}
	if rbac == nil {
		return fmt.Errorf("sync startup catalogs: no access service")
	}
	if menus == nil {
		return fmt.Errorf("sync startup catalogs: no navigation service")
	}
	return tx.WithinTx(ctx, func(txCtx context.Context) error {
		if err := rbac.SyncCatalog(txCtx); err != nil {
			return fmt.Errorf("sync access catalog: %w", err)
		}
		if err := menus.SyncSystemMenus(txCtx); err != nil {
			return fmt.Errorf("sync system menus: %w", err)
		}
		return nil
	})
}
