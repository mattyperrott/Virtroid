package httpapi

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/google/uuid"

	"virtroid/backend/internal/store"
)

var pathWildcard = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// uuidPathResources names, by the path segment before a wildcard, the row a
// uuid wildcard stands for and how a missing one is reported.
var uuidPathResources = map[string]struct {
	code    string
	message string
}{
	"devices":               {code: "device_not_found", message: store.ErrDeviceNotFound.Error()},
	"runtimes":              {code: "runtime_not_found", message: store.ErrRuntimeNotFound.Error()},
	"runtime-notifications": {code: "runtime_not_found", message: store.ErrRuntimeNotFound.Error()},
	"sessions":              {code: "session_not_found", message: store.ErrSessionNotFound.Error()},
}

// requireUUIDPathValues answers 404 for a route whose path wildcards name rows
// by uuid when one of them can't be a uuid. Such an ID used to reach a uuid
// column, where Postgres refuses it, and the refusal came back as a 500. No
// row has such an ID, for anyone, so answering before authentication tells a
// caller nothing; it also keeps the ID away from the capability lookup, which
// authenticates by it.
func requireUUIDPathValues(pattern string, next http.HandlerFunc) http.HandlerFunc {
	type wildcard struct {
		name    string
		code    string
		message string
	}
	var wildcards []wildcard
	segments := strings.Split(pattern, "/")
	for i, segment := range segments {
		match := pathWildcard.FindStringSubmatch(segment)
		if match == nil {
			continue
		}
		if i == 0 {
			panic("httpapi: uuid route " + pattern + " has no segment before " + segment)
		}
		resource, ok := uuidPathResources[segments[i-1]]
		if !ok {
			panic("httpapi: uuid route " + pattern + " names no known resource before " + segment)
		}
		wildcards = append(wildcards, wildcard{name: match[1], code: resource.code, message: resource.message})
	}
	if len(wildcards) == 0 {
		panic("httpapi: uuid route " + pattern + " has no wildcard")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		for _, wildcard := range wildcards {
			if !isCanonicalUUID(r.PathValue(wildcard.name)) {
				writeAPIError(w, http.StatusNotFound, wildcard.code, wildcard.message)
				return
			}
		}
		next(w, r)
	}
}

// isCanonicalUUID accepts only the 36-character form, which is all this
// service hands out and all Postgres is sure to take.
func isCanonicalUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	_, err := uuid.Parse(value)
	return err == nil
}
