package model

import (
	"errors"

	"gorm.io/gorm"
)

// UpdateVersePrices changes only the named entries in one pricing option.
// Merge against the locked database snapshot, never a host's earlier GET.
// A JSON null removes an override. Zero is an explicit price.
func UpdateVersePrices(key string, changes map[string]*float64) error {
	switch key {
	case "ModelRatio", "CompletionRatio", "CacheRatio", "CreateCacheRatio", "ImageRatio", "ModelPrice":
	default:
		return errors.New("unsupported sync price option")
	}
	if len(changes) == 0 {
		return errors.New("empty sync price update")
	}
	return mutateModelPricingOptions(func(_ *gorm.DB, values map[string]map[string]any) error {
		for name, price := range changes {
			previous := modelPricingValues(values, name)
			if price == nil {
				delete(values[key], name)
			} else {
				values[key][name] = *price
			}
			if err := validateModelPricing(name, modelPricingValues(values, name), previous); err != nil {
				return err
			}
		}
		return nil
	})
}
