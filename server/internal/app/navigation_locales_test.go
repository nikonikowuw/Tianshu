package app

import (
	"strings"
	"testing"

	"tianshu/internal/modules/navigation"
	"tianshu/internal/platform/i18n"
)

// TestSystemMenuTitlesTranslateInAssembledBundle guards the cross-module i18n contract for the
// built-in menu catalog: navigation owns every menu title key, including the permission button
// labels whose copy lives in the access permission catalog. Only the composition root registers
// all module locale bundles, so this is the single place where a missing key can be detected
// before a raw key ships to the UI.
func TestSystemMenuTitlesTranslateInAssembledBundle(t *testing.T) {
	bundle, err := initI18nBundle()
	if err != nil {
		t.Fatalf("initI18nBundle() error = %v", err)
	}

	menus := navigation.SystemMenus()
	if len(menus) == 0 {
		t.Fatal("navigation.SystemMenus() returned no built-in menu definitions")
	}

	// Keep the permission-button subset non-empty so a future shrink of the catalog cannot make the
	// loop below pass vacuously.
	var permissionButtons int
	for _, menu := range menus {
		if strings.HasPrefix(menu.TitleKey, "ACCESS_PERM_") {
			permissionButtons++
		}
	}
	if permissionButtons == 0 {
		t.Fatal("built-in menus contain no ACCESS_PERM_* permission button labels")
	}

	for _, menu := range menus {
		for _, lang := range []string{i18n.LangZhCN, i18n.LangEnUS} {
			if got := bundle.Translate(lang, menu.TitleKey, nil); got == "" || got == menu.TitleKey {
				t.Errorf("menu %s title key %s has no %q translation", menu.Code, menu.TitleKey, lang)
			}
		}
	}
}
