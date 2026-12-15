package pool

import (
	"context"
	"log"
	"strings"
	"time"
)

// KeepaliveRefreshTokens is keepalive_refresh_tokens: force a refresh-token exchange for each account.
func (s *Service) KeepaliveRefreshTokens(ctx context.Context, tokens []string) map[string]any {
	refreshed, errors := 0, []map[string]any{}
	for _, token := range uniqueNonEmpty(tokens) {
		before := s.ResolveAccessToken(token)
		after := s.RefreshAccessToken(ctx, before, true, "refresh_token_keepalive")
		account := s.GetAccount(after)
		if account == nil {
			continue
		}
		if message := strings.TrimSpace(str(account["last_token_refresh_error"])); message != "" {
			errors = append(errors, map[string]any{"token": AnonymizeToken(before), "error": message})
			continue
		}
		refreshed++
	}
	return map[string]any{"refreshed": refreshed, "errors": errors, "items": s.ListAccounts(), "relogined": 0}
}

// WatchTick is the account watcher's interval (ACCOUNT_WATCH_TICK_SECONDS): each tick only checks
// what is due — limited accounts past their reset time, expiring access tokens, refresh-token
// keepalives.
const WatchTick = 5 * time.Minute

// WatchOnce is account_watch_tick (main 433fa33). Normal accounts are checked live when picked for
// an image, so they get one full refresh per refresh_account_interval_minute (60 by default, read
// on every tick, no restart). Before, every normal and limited account was refreshed every 5
// minutes, 3 upstream requests each (~860 a day per account). Returns when the last full refresh
// ran (lastFull unchanged when it did not run now).
func (s *Service) WatchOnce(ctx context.Context, now time.Time, lastFull time.Time) time.Time {
	fullInterval := time.Duration(max(1, s.settings.RefreshAccountIntervalMinute())) * time.Minute
	fullDue := lastFull.IsZero() || now.Sub(lastFull) >= fullInterval
	limited := s.ListDueLimitedTokens(s.now())
	var normal []string
	if fullDue {
		normal = s.ListNormalTokens()
	}
	expiring := s.ListExpiringAccessTokens()
	tokens := uniqueNonEmpty(append(append(append([]string{}, limited...), normal...), expiring...))
	expiringSet := map[string]bool{}
	for _, token := range expiring {
		expiringSet[token] = true
	}
	keepalive := []string{}
	for _, token := range s.ListRefreshTokenKeepaliveTokens() {
		if !expiringSet[token] {
			keepalive = append(keepalive, token)
		}
	}
	if len(tokens) > 0 {
		log.Printf("[account-watcher] checking %d limited accounts due for reset, %d normal accounts, %d expiring access tokens",
			len(limited), len(normal), len(expiring))
		s.RefreshAccounts(ctx, tokens, "", false)
	}
	if len(keepalive) > 0 {
		log.Printf("[account-watcher] keepalive %d refresh tokens", len(keepalive))
		if result := s.KeepaliveRefreshTokens(ctx, keepalive); len(result["errors"].([]map[string]any)) > 0 {
			log.Printf("[account-watcher] keepalive errors: %v", result["errors"])
		}
	}
	if fullDue {
		return now
	}
	return lastFull
}

// Watch runs WatchOnce right away and then every WatchTick.
func (s *Service) Watch(ctx context.Context) {
	var lastFull time.Time
	for {
		started := time.Now()
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[account-watcher] fail %v", r)
				}
			}()
			lastFull = s.WatchOnce(ctx, started, lastFull)
		}()
		select {
		case <-ctx.Done():
			return
		case <-time.After(WatchTick):
		}
	}
}

// uniqueNonEmpty is list(dict.fromkeys(t for t in tokens if t)).
func uniqueNonEmpty(tokens []string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, token := range tokens {
		if token != "" && !seen[token] {
			seen[token] = true
			out = append(out, token)
		}
	}
	return out
}
