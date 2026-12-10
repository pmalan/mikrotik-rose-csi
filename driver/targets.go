package driver

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

// This file implements router-query target discovery: the driver interrogates
// RouterOS ("/disk/print detail") for the authoritative export names of a disk
// slot instead of deriving them locally from a configured prefix. The router
// is the single source of truth for iSCSI IQNs and NVMe-oF/TCP NQNs — if the
// router's naming ever differs from the historical fixed-prefix convention,
// the driver follows automatically.
//
// Discovery rides the same RouterOS management transport (ssh or api) as the
// rest of the CLI interaction (driver/mikrotik.go), so node-mode attach gains
// a dependency on the router. That is acceptable: attach was router-dependent
// anyway (the target portal and NVMe subsystem live on the router). Results
// are cached per slot; the CR watcher clears the cache on every config
// hot-reload (see server.go onSwap) so a switch to a different router cannot
// serve stale names.

// targetNames holds the RouterOS export names for one disk slot. Either name
// is empty when that transport is not exported for the slot.
type targetNames struct {
	iqn string // iscsi-server-iqn; "" when iscsi-export is off
	nqn string // nvme-tcp-server-nqn; "" when nvme-tcp-export is off
}

// targetResolver discovers and caches the export names of disk slots. The
// cache is keyed by slot name and only cleared on a config hot-reload: slot
// names are deterministic per volume ID, and RouterOS export names are stable
// for the lifetime of a disk.
type targetResolver struct {
	mt    *MikrotikClient
	mu    sync.Mutex
	cache map[string]targetNames
}

func newTargetResolver(mt *MikrotikClient) *targetResolver {
	return &targetResolver{mt: mt, cache: map[string]targetNames{}}
}

// RouterOS print-detail output wraps long quoted values across indented
// continuation lines (observed live even over non-tty SSH:
// iscsi-server-iqn="iqn...2843e6e33a7d87e2155-<newline+indent>906b3613").
// The regexes below match both the quoted and the unquoted form; "[^"]" spans
// newlines, so a wrapped quoted value is captured whole and then flattened.
// (Unquoted values are not expected for these properties — RouterOS quotes
// them — but the fallback keeps the parser honest if a firmware stops doing
// so for short values.)
var (
	iscsiNameRE = regexp.MustCompile(`iscsi-server-iqn=(?:"([^"]*)"|(\S+))`)
	nvmeNameRE  = regexp.MustCompile(`nvme-tcp-server-nqn=(?:"([^"]*)"|(\S+))`)
)

// parseTargetNames extracts the export names from a RouterOS "/disk/print
// detail" output block. Missing or empty properties yield empty strings (the
// transport is not exported for that slot).
func parseTargetNames(detailOutput string) targetNames {
	return targetNames{
		iqn: extractProp(detailOutput, iscsiNameRE),
		nqn: extractProp(detailOutput, nvmeNameRE),
	}
}

// extractProp returns the whitespace-flattened value of the first match of re
// in output, or "" when the property is absent or empty.
func extractProp(output string, re *regexp.Regexp) string {
	m := re.FindStringSubmatch(output)
	if m == nil {
		return ""
	}
	for _, g := range m[1:] {
		if g != "" {
			// RouterOS may wrap the value across lines; flattening the
			// whitespace restores the original token (same treatment
			// sourceVolumeSizeBytes gives to wrapped size fields).
			return strings.Join(strings.Fields(g), "")
		}
	}
	return ""
}

// namesForSlot returns the slot's export names, querying the router on cache
// miss. An empty disk-table answer is a STATE, not an error: no disk with
// that slot exists (or the slot exports nothing), so the slot simply has no
// names. NFS volume slots are permanently absent from the disk table, and
// NodeUnstageVolume relies on the empty-names result to skip transport
// teardown without logging a spurious discovery warning.
func (r *targetResolver) namesForSlot(ctx context.Context, slot string) (targetNames, error) {
	r.mu.Lock()
	if names, ok := r.cache[slot]; ok {
		r.mu.Unlock()
		return names, nil
	}
	r.mu.Unlock()

	out, err := r.mt.Run(ctx, fmt.Sprintf(`/disk/print detail where slot=%q`, slot))
	if err != nil {
		return targetNames{}, fmt.Errorf("discovering target names for slot %q: %w", slot, err)
	}
	var names targetNames
	if strings.TrimSpace(out) != "" {
		names = parseTargetNames(out)
	}

	// Cache the answer — including the empty one: a slot with no disk entry
	// has no exports, and the cache is cleared on every CR hot-reload anyway.
	r.mu.Lock()
	r.cache[slot] = names
	r.mu.Unlock()
	return names, nil
}

// nameFor returns the export name for one slot+protocol, turning the
// unavailable case into a targeted error (the slot has no disk entry, or the
// disk exists but that transport is not enabled for it).
func (r *targetResolver) nameFor(ctx context.Context, slot, protocol string) (string, error) {
	names, err := r.namesForSlot(ctx, slot)
	if err != nil {
		return "", err
	}
	switch protocol {
	case ProtocolNVMeTCP:
		if names.nqn == "" {
			return "", fmt.Errorf("RouterOS disk slot %q is not exported as NVMe-oF/TCP (missing disk, or nvme-tcp-export disabled?)", slot)
		}
		return names.nqn, nil
	default:
		if names.iqn == "" {
			return "", fmt.Errorf("RouterOS disk slot %q is not exported as iSCSI (missing disk, or iscsi-export disabled?)", slot)
		}
		return names.iqn, nil
	}
}

// clear drops every cached entry. Called on every CR hot-reload: the new
// config may point at a different router, and export names may have been
// renamed while the driver was running.
func (r *targetResolver) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cache = make(map[string]targetNames)
}
