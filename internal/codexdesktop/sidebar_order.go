package codexdesktop

import (
	"context"
	"os"
	"path/filepath"

	"github.com/jacobcxdev/cq/internal/dots"
)

func (c Controller) setSidebarOrder(ctx context.Context, s *Settings, input string) (map[string]any, error) {
	order, err := dots.ResolveSidebarOrder(input, s.Dots, func() map[string]string {
		labels, _ := NewAwareness(s, c.client(s), c.evaluator(s)).Names(ctx, true)
		return labels
	})
	if err != nil {
		return nil, err
	}
	if err := SaveJSON(filepath.Join(c.Root, "sidebar-order.json"), order); err != nil {
		return nil, err
	}
	result := map[string]any{"saved": true, "order": order.Handles, "sidebar_refreshed": false, "sidebar_order_applied": false}
	if s.IntegrationMode == "native" {
		expression := order.Script(s.Dots)
		values, err := c.evaluator(s).EvaluateAll(ctx, nativeAsset(expression, s))
		if err == nil {
			for _, raw := range values {
				if row, ok := raw.(map[string]any); ok && row["refreshed"] == true {
					result["sidebar_refreshed"] = true
					result["sidebar_order_applied"] = row["order_applied"] == true
				}
			}
		}
	}
	return result, nil
}

func orderedSidebarProfiles(s *Settings, profiles []map[string]any) ([]map[string]any, error) {
	path := filepath.Join(filepath.Dir(s.RuntimeRoot), "sidebar-order.json")
	var order dots.SidebarOrder
	if err := coordinationRead(path, &order); err != nil {
		if os.IsNotExist(err) {
			return profiles, nil
		}
		return nil, err
	}
	return order.Apply(s.Dots, profiles)
}
