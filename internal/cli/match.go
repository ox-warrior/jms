package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/leiyupeng/jumpserver-cli/internal/jmsd"
)

// ErrAssetNotFound and ErrAssetAmbiguous are matchAsset's two failure modes,
// distinct so a caller can report each one usefully (candidates on
// ambiguous, "try a refresh" on not-found).
var (
	ErrAssetNotFound  = errors.New("no asset with that name or IP")
	ErrAssetAmbiguous = errors.New("multiple assets with that name or IP")
)

// matchAsset finds the one asset matching kind and name exactly. name may
// also be the asset's address (IP), still exact: two assets on one IP are
// reported as ambiguous like two with one name.
// docs/PLAN.md §8.1 requires exact matching, case-sensitive, with no
// fuzzy/prefix fallback: a headless "-c" run has nobody watching to catch a
// wrong guess before it mints a real, audited connection ticket.
//
// JumpServer allows the same asset name to appear more than once (different
// nodes, different orgs), so more than one exact match is a real outcome, not
// a bug -- reported as ErrAssetAmbiguous rather than picked between.
func matchAsset(assets []jmsd.AssetRow, kind jmsd.ResourceKind, name string) (jmsd.AssetRow, []jmsd.AssetRow, error) {
	var matches []jmsd.AssetRow
	for _, a := range assets {
		if jmsd.MatchesKind(kind, a.Category, a.Type) && (a.Name == name || a.Address == name) {
			matches = append(matches, a)
		}
	}
	switch len(matches) {
	case 0:
		return jmsd.AssetRow{}, nil, ErrAssetNotFound
	case 1:
		return matches[0], matches, nil
	default:
		return jmsd.AssetRow{}, matches, ErrAssetAmbiguous
	}
}

// matchAssetByAddress matches only the asset's real Address (never Name), used
// by automatic fallbacks (Aurora writer endpoint and DNS A-record resolution)
// so a misleading asset Name can never hijack a fallback connection.
func matchAssetByAddress(assets []jmsd.AssetRow, kind jmsd.ResourceKind, address string) (jmsd.AssetRow, bool) {
	var found jmsd.AssetRow
	count := 0
	for _, a := range assets {
		if jmsd.MatchesKind(kind, a.Category, a.Type) && strings.EqualFold(a.Address, address) {
			found = a
			count++
			if count > 1 {
				return jmsd.AssetRow{}, false
			}
		}
	}
	return found, count == 1
}

// ErrAccountNotFound and ErrAccountAmbiguous are matchAccountByUsername's two
// failure modes.
var (
	ErrAccountNotFound  = errors.New("no account with that username")
	ErrAccountAmbiguous = errors.New("multiple accounts with that username")
)

// matchAccountByUsername finds the account whose Username equals username
// exactly. Username, not Alias: Alias is what jmsd's ticket-minting call
// actually takes (docs/PLAN.md §5), but nothing in the TUI ever shows it to a
// human, so nobody types it by that name -- "root" means the Username.
//
// A JumpServer asset can carry two accounts with the same Username (one
// manually added, one auto-discovered) -- reported as ErrAccountAmbiguous
// rather than picked between, the same call docs/PLAN.md §8.1 makes for asset
// names.
func matchAccountByUsername(options []jmsd.AccountOption, username string) (jmsd.AccountOption, error) {
	var matches []jmsd.AccountOption
	for _, a := range options {
		if a.Username == username {
			matches = append(matches, a)
		}
	}
	switch len(matches) {
	case 0:
		return jmsd.AccountOption{}, ErrAccountNotFound
	case 1:
		return matches[0], nil
	default:
		return jmsd.AccountOption{}, ErrAccountAmbiguous
	}
}

// describeAccount renders one candidate account. Username leads because
// --account matches on Username -- the reader is being shown what to type.
func describeAccount(a jmsd.AccountOption) string {
	if a.Name == "" || a.Name == a.Username {
		return a.Username
	}
	return fmt.Sprintf("%s (%s)", a.Username, a.Name)
}

// describeAccounts renders every candidate account for an error message, e.g.
// when --account matched none or several.
func describeAccounts(options []jmsd.AccountOption) string {
	names := make([]string, len(options))
	for i, a := range options {
		names[i] = describeAccount(a)
	}
	return strings.Join(names, ", ")
}

// auroraWriterAddress maps an AWS Aurora reader endpoint (.cluster-ro-) to its
// exact same-cluster writer endpoint (.cluster-). Only applied on read-only
// database queries after an exact match misses.
func auroraWriterAddress(name string) (string, bool) {
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, ".rds.amazonaws.com") {
		return "", false
	}
	idx := strings.Index(lower, ".cluster-ro-")
	if idx < 0 {
		return "", false
	}
	return name[:idx] + ".cluster-" + name[idx+len(".cluster-ro-"):], true
}

// lookupHostIPv4 resolves unique IPv4 A records for a domain name with a short
// timeout; replaced in tests.
var lookupHostIPv4 = func(ctx context.Context, host string) ([]string, error) {
	dnsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(dnsCtx, "ip4", host)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(ips))
	var out []string
	for _, ip := range ips {
		s := ip.String()
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out, nil
}

// fallbackMatchAsset tries two conservative address-only exact-asset fallbacks
// when a DB target misses after cache refresh:
//  1. Aurora .cluster-ro- -> exact same-cluster .cluster- Address (read-only queries only).
//  2. Domain with a single IPv4 A record -> unique same-kind asset with that Address.
//
// Returns (asset, notice, auroraFallback, true) on a unique match; notice
// explains the actual target connected so callers never mistake writer state
// for reader state.
func fallbackMatchAsset(ctx context.Context, assets []jmsd.AssetRow, kind jmsd.ResourceKind, name string, readOnlyQuery bool) (jmsd.AssetRow, string, bool, bool) {
	if kind != jmsd.ResourceRDS && kind != jmsd.ResourceRedis {
		return jmsd.AssetRow{}, "", false, false
	}
	if readOnlyQuery && kind == jmsd.ResourceRDS {
		if writer, ok := auroraWriterAddress(name); ok {
			if asset, ok := matchAssetByAddress(assets, kind, writer); ok {
				note := fmt.Sprintf("reader endpoint %s not registered; fell back to writer %s (%s) in read-only query mode (note: reflects writer state, not reader)",
					name, asset.Name, asset.Address)
				return asset, note, true, true
			}
		}
	}
	if net.ParseIP(name) == nil && strings.Contains(name, ".") {
		if ips, err := lookupHostIPv4(ctx, name); err == nil && len(ips) == 1 {
			if asset, ok := matchAssetByAddress(assets, kind, ips[0]); ok {
				note := fmt.Sprintf("%s resolved to %s; matched asset %s (%s)",
					name, ips[0], asset.Name, asset.Address)
				return asset, note, false, true
			}
		}
	}
	return jmsd.AssetRow{}, "", false, false
}

// genericTokens are common environment/role/protocol words that appear on
// dozens of unrelated assets and therefore cannot by themselves identify a
// business service when ranking similarAssets candidates.
var genericTokens = map[string]bool{
	"prod": true, "production": true, "prd": true, "staging": true, "stg": true,
	"dev": true, "test": true, "qa": true, "pre": true, "gray": true, "canary": true,
	"redis": true, "rds": true, "mysql": true, "mariadb": true, "pg": true, "postgres": true,
	"postgresql": true, "mongo": true, "mongodb": true, "db": true, "cache": true,
	"master": true, "slave": true, "replica": true, "reader": true, "writer": true,
	"primary": true, "standby": true, "ro": true, "rw": true, "internal": true, "external": true,
	"aws": true, "ali": true, "aliyun": true, "gcp": true, "cluster": true, "node": true,
	"svc": true, "service": true, "server": true, "host": true, "new": true,
}

func nameTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return r == '-' || r == '_' || r == '.'
	})
}

func isDistinctiveToken(tok string) bool {
	if len(tok) < 2 || genericTokens[tok] {
		return false
	}
	allDigits := true
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			allDigits = false
			break
		}
	}
	return !allDigits
}

// tokenOverlapScore scores how strongly a query's first DNS label shares
// distinctive business-name segments with an asset's name/address. Returns 0
// when there is not enough distinctive overlap.
func tokenOverlapScore(queryTokens []string, queryDistinctive map[string]bool, candidate string) int {
	if len(queryDistinctive) == 0 {
		return 0
	}
	candTokens := nameTokens(candidate)
	if len(candTokens) == 0 {
		return 0
	}
	candSet := make(map[string]bool, len(candTokens))
	for _, t := range candTokens {
		candSet[t] = true
	}
	sharedDistinct := 0
	longestSingle := 0
	for t := range queryDistinctive {
		if candSet[t] {
			sharedDistinct++
			if len(t) > longestSingle {
				longestSingle = len(t)
			}
		}
	}
	if sharedDistinct == 0 {
		return 0
	}
	// Require >=2 distinctive tokens when the query has multiple, or one >=4-char
	// distinctive token when the query only has one, so common prefixes like "prod"
	// never flood the candidate list.
	if len(queryDistinctive) >= 2 && sharedDistinct < 2 {
		return 0
	}
	if len(queryDistinctive) == 1 && longestSingle < 4 {
		return 0
	}
	prefixLen := 0
	for prefixLen < len(queryTokens) && prefixLen < len(candTokens) && queryTokens[prefixLen] == candTokens[prefixLen] {
		prefixLen++
	}
	return sharedDistinct*10 + prefixLen*3
}

// maxSimilar caps the list a miss prints: the point is "did you mean", and a
// one-word guess like "db" can hit hundreds of assets.
const maxSimilar = 10

// similarAssets is what a miss offers instead of a bare "not found": the
// caller's assets of the same kind whose name or address contains what was
// typed, case-insensitively, or shares distinctive business-name segments from
// the first DNS label (e.g. a domain whose JumpServer asset uses an IP suffix
// instead of "-master-br002-internal").
//
// Only ever listed, never connected to: matchAsset stays exact (§8.1).
func similarAssets(assets []jmsd.AssetRow, kind jmsd.ResourceKind, name string) []jmsd.AssetRow {
	lower := strings.ToLower(name)
	keys := []string{lower}
	firstLabel := lower
	hasDot := false
	isIP := net.ParseIP(name) != nil
	if label, _, ok := strings.Cut(lower, "."); ok && label != "" && !isIP {
		firstLabel = label
		hasDot = true
	}
	var queryTokens []string
	queryDistinctive := map[string]bool{}
	if !isIP {
		queryTokens = nameTokens(firstLabel)
		for _, t := range queryTokens {
			if isDistinctiveToken(t) {
				queryDistinctive[t] = true
			}
		}
		if hasDot && len(queryDistinctive) > 0 {
			keys = append(keys, firstLabel)
		}
	}

	type scored struct {
		asset jmsd.AssetRow
		score int
	}
	var hits []scored
	for _, a := range assets {
		if !jmsd.MatchesKind(kind, a.Category, a.Type) {
			continue
		}
		n, addr := strings.ToLower(a.Name), strings.ToLower(a.Address)
		score := 0
		for _, k := range keys {
			if strings.Contains(n, k) || strings.Contains(addr, k) {
				score = 1000
				break
			}
		}
		if score == 0 && len(queryDistinctive) > 0 {
			score = max(tokenOverlapScore(queryTokens, queryDistinctive, a.Name),
				tokenOverlapScore(queryTokens, queryDistinctive, a.Address))
		}
		if score > 0 {
			hits = append(hits, scored{asset: a, score: score})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].asset.Name < hits[j].asset.Name
	})
	out := make([]jmsd.AssetRow, len(hits))
	for i, h := range hits {
		out[i] = h.asset
	}
	return out
}

// describeSimilar renders similarAssets for an error message: name and
// address, since either one is what the caller can pass back.
func describeSimilar(assets []jmsd.AssetRow) string {
	names := make([]string, 0, maxSimilar)
	for _, a := range assets[:min(len(assets), maxSimilar)] {
		names = append(names, fmt.Sprintf("%s (%s)", a.Name, a.Address))
	}
	more := ""
	if len(assets) > maxSimilar {
		more = fmt.Sprintf(", ... %d more", len(assets)-maxSimilar)
	}
	return strings.Join(names, ", ") + more
}

// describeAssets renders every candidate asset for an error message, e.g.
// when a "-c" name matched more than one asset.
func describeAssets(assets []jmsd.AssetRow) string {
	names := make([]string, len(assets))
	for i, a := range assets {
		names[i] = fmt.Sprintf("%s (id=%s)", a.Name, a.ID)
	}
	return strings.Join(names, ", ")
}
