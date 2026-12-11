package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"

	"github.com/gaspardpetit/nfrx/core/logx"
	"github.com/gaspardpetit/nfrx/sdk/base/activity"
	baseauth "github.com/gaspardpetit/nfrx/sdk/base/auth"
)

func activityProxies(values []string) activity.Proxies {
	var proxies activity.Proxies
	for _, value := range values {
		if prefix, err := netip.ParsePrefix(value); err == nil {
			proxies = append(proxies, prefix.Masked())
		} else if addr, err := netip.ParseAddr(value); err == nil && addr.Zone() == "" {
			addr = addr.Unmap()
			proxies = append(proxies, netip.PrefixFrom(addr, addr.BitLen()))
		} else {
			logx.Log.Warn().Msg("ignored invalid client activity trusted proxy")
		}
	}
	return proxies
}

func activitySnapshotHandler(store *activity.Store, includeIdentity, capturedIdentity bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		offset, _ := strconv.Atoi(r.URL.Query().Get("finished_offset"))
		view := store.SnapshotService(100, max(0, offset), r.URL.Query().Get("service"))
		if includeIdentity {
			w.Header().Set("X-NFRX-Activity-Identity", "included")
		} else if capturedIdentity {
			for _, records := range [][]activity.Record{view.Ongoing, view.Finished} {
				for i := range records {
					records[i].UserID = ""
					records[i].ClientIP = activity.MaskClientIP(records[i].ClientIP)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(view)
	}
}

func activityHandler(store *activity.Store, key string, roles []string, proxies activity.Proxies, stateAuth func(http.Handler) http.Handler, captureIdentity bool) http.HandlerFunc {
	redacted := stateAuth(activitySnapshotHandler(store, false, captureIdentity))
	identified := activitySnapshotHandler(store, true, captureIdentity)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if (key != "" && subtle.ConstantTimeCompare([]byte(baseauth.ExtractBearer(r)), []byte(key)) == 1) ||
			(len(roles) > 0 && proxies.Trusts(r) && baseauth.HasAnyAllowedRole(r.Header.Get("X-User-Roles"), roles)) {
			identified.ServeHTTP(w, r)
			return
		}
		redacted.ServeHTTP(w, r)
	}
}
