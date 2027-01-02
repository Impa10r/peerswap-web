package main

import (
	"net/http"
	"net/url"
	"path"
	"peerswap-web/cmd/psweb/config"
	"strings"
)

// Middleware to check authentication
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Normalize the path: decoded, and with ./.. resolved, so prefix
		// checks can't be bypassed via traversal or trailing garbage.
		cleanPath := path.Clean(r.URL.Path)

		// the CA download and the trust check must work before anything is
		// installed, whatever the authentication mode
		if cleanPath == "/downloadca" || cleanPath == tlsCheckPath {
			next.ServeHTTP(w, r)
			return
		}

		if config.Config.SecureConnection {
			if r.TLS != nil {
				if config.Config.Password == "" {
					// set on start, so only if generating it failed
					http.Error(w, "No login password is set, see psweb.log", http.StatusForbidden)
					return
				}
				if !isAuthenticated(r) && !isExemptPath(cleanPath) {
					if config.Config.ShowGeneratedPassword {
						http.Redirect(w, r, "/savepassword", http.StatusFound)
						return
					}
					http.Redirect(w, r, "/login", http.StatusFound)
					return
				}
			} else {
				http.Error(w, "Requires TLS connection", http.StatusForbidden)
				return
			}
		}

		// the address in the browser is missing from the server certificate:
		// open Config with it filled in, so saving adds it
		if config.Config.SecureConnection && cleanPath != "/config" && !isExemptPath(cleanPath) {
			if host := hostNotCovered(r); host != "" {
				http.Redirect(w, r, "/config?addhost="+url.QueryEscape(host), http.StatusFound)
				return
			}
		}

		// proceed
		next.ServeHTTP(w, r)
	})
}

// isExemptPath reports whether the cleaned request path is allowed
// without authentication (the login page itself and static assets).
func isExemptPath(cleanPath string) bool {
	if cleanPath == "/login" || cleanPath == "/savepassword" {
		return true
	}
	if cleanPath == "/static" || strings.HasPrefix(cleanPath, "/static/") {
		return true
	}
	return false
}

// sessionName names the login cookie after the port: browsers share cookies
// between ports of a host, so two instances on one machine (LND and CLN)
// would overwrite each other's logins
func sessionName() string {
	return "psweb_session_" + config.Config.SecurePort
}

func isAuthenticated(r *http.Request) bool {
	session, _ := store.Get(r, sessionName())
	auth, ok := session.Values["authenticated"].(bool)
	return ok && auth
}
