package store

import (
	"encoding/json"
	"errors"
)

// Catalog state is endpoint-scoped, just like manual overrides. Failed refreshes
// keep the last successful rates; successful refreshes replace them atomically.
type UsageCatalogState struct {
	Provider  string `json:"provider"`
	CheckedAt int64  `json:"checkedAt"`
	FetchedAt int64  `json:"fetchedAt"`
	Error     string `json:"error,omitempty"`
}

func (s *Store) UsageCatalog(provider string) UsageCatalogState {
	state := UsageCatalogState{Provider: NormalizeProviderKey(provider)}
	if s.activitiesDB == nil {
		return state
	}
	var b string
	if s.activitiesDB.QueryRow(`SELECT detail FROM usage_catalogs WHERE provider=?`, state.Provider).Scan(&b) == nil {
		_ = json.Unmarshal([]byte(b), &state)
	}
	return state
}

func (s *Store) SaveUsageCatalog(state UsageCatalogState, prices []UsagePrice) error {
	if s.activitiesDB == nil {
		return errors.New("usage storage unavailable")
	}
	state.Provider = NormalizeProviderKey(state.Provider)
	tx, err := s.activitiesDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if state.Error == "" {
		if _, err = tx.Exec(`DELETE FROM usage_catalog_prices WHERE provider=?`, state.Provider); err != nil {
			return err
		}
		for _, p := range prices {
			p.Provider = state.Provider
			b, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(`INSERT INTO usage_catalog_prices VALUES(?,?,?) ON CONFLICT(provider,model) DO UPDATE SET detail=excluded.detail`, state.Provider, p.Model, string(b)); err != nil {
				return err
			}
		}
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO usage_catalogs VALUES(?,?) ON CONFLICT(provider) DO UPDATE SET detail=excluded.detail`, state.Provider, string(b)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ResetUsagePrice(provider, model string) error {
	if s.activitiesDB == nil {
		return errors.New("usage storage unavailable")
	}
	_, err := s.activitiesDB.Exec(`DELETE FROM usage_prices WHERE provider=? AND model=?`, NormalizeProviderKey(provider), model)
	return err
}

func (s *Store) ProviderUsagePrices(provider string) ([]UsagePrice, error) {
	if s.activitiesDB == nil {
		return nil, errors.New("usage storage unavailable")
	}
	provider = NormalizeProviderKey(provider)
	rows, err := s.activitiesDB.Query(`SELECT model FROM usage_prices WHERE provider=? UNION SELECT model FROM usage_catalog_prices WHERE provider=? ORDER BY model`, provider, provider)
	if err != nil {
		return nil, err
	}
	var models []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			rows.Close()
			return nil, err
		}
		models = append(models, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	prices := []UsagePrice{}
	for _, m := range models {
		if p := s.UsagePrice(provider, m); p != nil {
			prices = append(prices, *p)
		}
	}
	return prices, nil
}
