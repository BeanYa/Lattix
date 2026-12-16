package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type ExchangeRate struct {
	BaseCurrency  string `json:"base_currency"`
	QuoteCurrency string `json:"quote_currency"`
	Rate          string `json:"rate"`
	RateDate      string `json:"rate_date"`
	Source        string `json:"source"`
	FetchedAt     string `json:"fetched_at"`
}

type CustomExchangeRate struct {
	ID             int64  `json:"id"`
	SourceCurrency string `json:"source_currency"`
	SourceAmount   string `json:"source_amount"`
	TargetCurrency string `json:"target_currency"`
	TargetAmount   string `json:"target_amount"`
	Enabled        bool   `json:"enabled"`
	UpdatedAt      string `json:"updated_at"`
}

func (s *Store) ReplaceExchangeRates(ctx context.Context, rates []ExchangeRate) error {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range rates {
		if _, err := tx.ExecContext(ctx, `INSERT INTO exchange_rates
			(base_currency, quote_currency, rate, rate_date, source, fetched_at) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(base_currency, quote_currency) DO UPDATE SET rate=excluded.rate, rate_date=excluded.rate_date,
			source=excluded.source, fetched_at=excluded.fetched_at`, r.BaseCurrency, r.QuoteCurrency, r.Rate, r.RateDate, r.Source, r.FetchedAt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.caches.exchangeMu.Lock()
	s.caches.exchangeGen++
	s.caches.exchangeValid = false
	s.caches.exchange = nil
	s.caches.exchangeMu.Unlock()
	return nil
}

func (s *Store) ExchangeRates(ctx context.Context) ([]ExchangeRate, error) {
	s.caches.exchangeMu.RLock()
	if s.caches.exchangeValid {
		out := append([]ExchangeRate(nil), s.caches.exchange...)
		s.caches.exchangeMu.RUnlock()
		return out, nil
	}
	gen := s.caches.exchangeGen
	s.caches.exchangeMu.RUnlock()
	rows, err := s.conn.QueryContext(ctx, `SELECT base_currency, quote_currency, rate, rate_date, source, fetched_at FROM exchange_rates ORDER BY base_currency, quote_currency`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExchangeRate
	for rows.Next() {
		var r ExchangeRate
		if err := rows.Scan(&r.BaseCurrency, &r.QuoteCurrency, &r.Rate, &r.RateDate, &r.Source, &r.FetchedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.caches.exchangeMu.Lock()
	if s.caches.exchangeGen == gen {
		s.caches.exchangeGen++
		s.caches.exchange = append([]ExchangeRate(nil), out...)
		s.caches.exchangeValid = true
	}
	s.caches.exchangeMu.Unlock()
	return out, nil
}

func (s *Store) LatestExchangeFetch(ctx context.Context) (time.Time, error) {
	var value sql.NullTime
	err := s.conn.QueryRowContext(ctx, `SELECT MAX(fetched_at) FROM exchange_rates`).Scan(&value)
	if err != nil || !value.Valid {
		return time.Time{}, err
	}
	return value.Time, nil
}

func (s *Store) ListCustomExchangeRates(ctx context.Context) ([]CustomExchangeRate, error) {
	s.caches.customExchangeMu.RLock()
	if s.caches.customExchangeValid {
		out := append([]CustomExchangeRate(nil), s.caches.customExchange...)
		s.caches.customExchangeMu.RUnlock()
		return out, nil
	}
	gen := s.caches.customExchangeGen
	s.caches.customExchangeMu.RUnlock()
	rows, err := s.conn.QueryContext(ctx, `SELECT id, source_currency, source_amount, target_currency, target_amount, enabled, updated_at FROM custom_exchange_rates ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomExchangeRate
	for rows.Next() {
		var r CustomExchangeRate
		if err := rows.Scan(&r.ID, &r.SourceCurrency, &r.SourceAmount, &r.TargetCurrency, &r.TargetAmount, &r.Enabled, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.caches.customExchangeMu.Lock()
	if s.caches.customExchangeGen == gen {
		s.caches.customExchangeGen++
		s.caches.customExchange = append([]CustomExchangeRate(nil), out...)
		s.caches.customExchangeValid = true
	}
	s.caches.customExchangeMu.Unlock()
	return out, nil
}

func (s *Store) UpsertCustomExchangeRate(ctx context.Context, r CustomExchangeRate) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var existingID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM custom_exchange_rates WHERE source_currency = ?`, r.SourceCurrency).Scan(&existingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil && existingID != r.ID {
		return 0, errors.New("该源币种已存在自定义汇率")
	}
	if r.Enabled {
		if _, err := tx.ExecContext(ctx, `UPDATE custom_exchange_rates SET enabled = 0
			WHERE enabled = 1 AND target_currency = ? AND id <> ?`, r.TargetCurrency, r.ID); err != nil {
			return 0, err
		}
	}
	if r.ID == 0 {
		res, err := tx.ExecContext(ctx, `INSERT INTO custom_exchange_rates (source_currency, source_amount, target_currency, target_amount, enabled) VALUES (?, ?, ?, ?, ?)`, r.SourceCurrency, r.SourceAmount, r.TargetCurrency, r.TargetAmount, r.Enabled)
		if err != nil {
			return 0, err
		}
		r.ID, _ = res.LastInsertId()
	} else {
		res, err := tx.ExecContext(ctx, `UPDATE custom_exchange_rates SET source_currency=?, source_amount=?, target_currency=?, target_amount=?, enabled=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, r.SourceCurrency, r.SourceAmount, r.TargetCurrency, r.TargetAmount, r.Enabled, r.ID)
		if err != nil {
			return 0, err
		}
		if changed, _ := res.RowsAffected(); changed == 0 {
			return 0, ErrNotFound
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.caches.customExchangeMu.Lock()
	s.caches.customExchangeGen++
	s.caches.customExchangeValid = false
	s.caches.customExchange = nil
	s.caches.customExchangeMu.Unlock()
	return r.ID, nil
}

func (s *Store) DeleteCustomExchangeRate(ctx context.Context, id int64) error {
	_, err := s.conn.ExecContext(ctx, `DELETE FROM custom_exchange_rates WHERE id = ?`, id)
	if err != nil {
		return err
	}
	s.caches.customExchangeMu.Lock()
	s.caches.customExchangeGen++
	s.caches.customExchangeValid = false
	s.caches.customExchange = nil
	s.caches.customExchangeMu.Unlock()
	return nil
}
