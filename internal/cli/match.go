package cli

import (
	"errors"
	"fmt"
	"net"
	"strings"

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

// maxSimilar caps the list a miss prints: the point is "did you mean", and a
// one-word guess like "db" can hit hundreds of assets.
const maxSimilar = 10

// similarAssets is what a miss offers instead of a bare "not found": the
// caller's assets of the same kind whose name or address contains what was
// typed, case-insensitively. A hostname's first label is tried too, because
// the usual miss is an address JumpServer never registered -- an RDS reader
// endpoint "x.cluster-ro-..." whose writer "x.cluster-..." is the asset.
//
// Only ever listed, never connected to: matchAsset stays exact (§8.1), so the
// caller -- an agent or script -- has to come back with one of these names.
func similarAssets(assets []jmsd.AssetRow, kind jmsd.ResourceKind, name string) []jmsd.AssetRow {
	keys := []string{strings.ToLower(name)}
	if label, _, ok := strings.Cut(keys[0], "."); ok && label != "" && net.ParseIP(name) == nil {
		keys = append(keys, label)
	}
	var out []jmsd.AssetRow
	for _, a := range assets {
		if !jmsd.MatchesKind(kind, a.Category, a.Type) {
			continue
		}
		n, addr := strings.ToLower(a.Name), strings.ToLower(a.Address)
		for _, k := range keys {
			if strings.Contains(n, k) || strings.Contains(addr, k) {
				out = append(out, a)
				break
			}
		}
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
