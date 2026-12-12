package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/ziembor/mailpit/config"
	"github.com/ziembor/mailpit/internal/auth"
	"github.com/ziembor/mailpit/internal/jmap"
	"github.com/ziembor/mailpit/internal/logger"
	"github.com/ziembor/mailpit/internal/storage"
)

// registerJMAPRoutes registers the JMAP routes, which only exist if JMAP credentials are set
func registerJMAPRoutes(r *http.ServeMux) {
	if auth.JMAPCredentials == nil {
		return
	}

	// this records changes from now on, so that clients can ask what they are
	if err := storage.EnableChangeLog(); err != nil {
		logger.Log().Errorf("[jmap] %s", err.Error())
	}

	logger.Log().Infof("[jmap] enabled at %s.well-known/jmap", config.Webroot)

	session := jmapAuthMiddleware(jmap.SessionHandler)

	r.HandleFunc("GET "+config.Webroot+".well-known/jmap", session)
	// clients look for it at the root of the server, whatever the webroot is
	if config.Webroot != "/" {
		r.HandleFunc("GET /.well-known/jmap", session)
	}
	r.HandleFunc("GET "+config.Webroot+"jmap/session", session)
	r.HandleFunc("POST "+config.Webroot+"jmap/api", jmapAuthMiddleware(jmap.APIHandler))
	r.HandleFunc("GET "+config.Webroot+"jmap/download/{accountId}/{blobId}/{name}", jmapAuthMiddleware(jmap.DownloadHandler))

	events := jmapAuthMiddleware(jmap.EventSourceHandler)
	r.HandleFunc("GET "+config.Webroot+"jmap/eventsource", func(w http.ResponseWriter, r *http.Request) {
		// events must be sent as they happen, which compression would prevent
		r.Header.Del("Accept-Encoding")
		events(w, r)
	})

	upload := jmapAuthMiddleware(jmap.UploadHandler)
	r.HandleFunc("POST "+config.Webroot+"jmap/upload/{accountId}", func(w http.ResponseWriter, r *http.Request) {
		// uploads can be larger than other requests, and the handler limits them itself
		upload(w, r.WithContext(context.WithValue(r.Context(), bodyLimitKey, int64(jmap.UploadLimit()))))
	})

	// CORS preflight requests
	r.HandleFunc("OPTIONS "+config.Webroot+"jmap/", jmapAuthMiddleware(func(http.ResponseWriter, *http.Request) {}))
}

// isJMAPRoute returns whether the path is part of JMAP
func isJMAPRoute(path string) bool {
	return strings.HasPrefix(path, config.Webroot+"jmap/") ||
		path == config.Webroot+".well-known/jmap" || path == "/.well-known/jmap"
}

// jmapAuthMiddleware requires the JMAP credentials in place of those of the web UI
func jmapAuthMiddleware(fn http.HandlerFunc) http.HandlerFunc {
	next := middleWareFunc(fn)

	return func(w http.ResponseWriter, r *http.Request) {
		// browsers send preflight requests without credentials
		preflight := AccessControlAllowOrigin != "" && r.Method == http.MethodOptions

		if !preflight {
			user, pass, ok := r.BasicAuth()
			if !ok || !auth.JMAPCredentials.Match(user, pass) {
				// the Host is checked before anything says that this server exists
				if !hostAccessControl(r) {
					http.Error(w, "Blocked due to disallowed Host header", http.StatusForbidden)
					return
				}
				basicAuthResponse(w)
				return
			}
		}

		next(w, r.WithContext(context.WithValue(r.Context(), skipUIAuthKey, true)))
	}
}
