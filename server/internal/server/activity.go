package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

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

func activitySnapshotHandler(store *activity.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		offset, _ := strconv.Atoi(r.URL.Query().Get("finished_offset"))
		_ = json.NewEncoder(w).Encode(store.SnapshotService(100, max(0, offset), r.URL.Query().Get("service")))
	}
}

func activityHandler(store *activity.Store, key string, roles []string, proxies activity.Proxies) http.HandlerFunc {
	read := activitySnapshotHandler(store)
	checkRoles := baseauth.BearerAnyOrRolesMiddleware(nil, roles)(read)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if key != "" && subtle.ConstantTimeCompare([]byte(baseauth.ExtractBearer(r)), []byte(key)) == 1 {
			read.ServeHTTP(w, r)
			return
		}
		if len(roles) > 0 && proxies.Trusts(r) && strings.TrimSpace(r.Header.Get("X-User-Roles")) != "" {
			checkRoles.ServeHTTP(w, r)
			return
		}
		http.Error(w, "operator access required", http.StatusUnauthorized)
	}
}
