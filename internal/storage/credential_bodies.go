package storage

import (
	"net/url"
	"slices"
	"strings"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

// The annotations an event keeps when its content is left out: its scope, the
// authorization and quota decisions, and the tenant the UI shows.
var (
	keptAnnotations        = []string{"quota.miloapis.com/outcome", "tenant.type", "tenant.name"}
	keptAnnotationPrefixes = []string{"platform.miloapis.com/scope.", "authorization.k8s.io/"}
)

// omitCredentialBodies removes what a request sent and received from an event
// about a resource that carries credentials, or about a query whose results
// can repeat such events. An event with bodies that names no resource is
// treated the same way. Access to the audit log does not include access to
// those resources, whatever level the audit policy recorded.
func omitCredentialBodies(event *auditv1.Event) {
	hasBody := event.RequestObject != nil || event.ResponseObject != nil
	unknownResource := event.ObjectRef == nil || event.ObjectRef.Resource == ""
	if !carriesCredentials(event.ObjectRef) && (!unknownResource || !hasBody) {
		return
	}
	event.RequestObject, event.ResponseObject = nil, nil
	event.RequestURI = withoutQuery(event.RequestURI)
	if event.ResponseStatus != nil {
		event.ResponseStatus.Message, event.ResponseStatus.Details = "", nil
	}
	for key := range event.Annotations {
		if !keepsAnnotation(key) {
			delete(event.Annotations, key)
		}
	}
}

// OmitsRecordedBodies reports whether audit results leave out bodies that the
// audit policy recorded for the event.
func OmitsRecordedBodies(event *auditv1.Event) bool {
	recorded := event.Level == auditv1.LevelRequest || event.Level == auditv1.LevelRequestResponse
	return recorded && carriesCredentials(event.ObjectRef)
}

func carriesCredentials(ref *auditv1.ObjectReference) bool {
	if ref == nil {
		return false
	}
	resource, subresource, joined := strings.Cut(strings.ToLower(ref.Resource), "/")
	if !joined {
		subresource = strings.ToLower(ref.Subresource)
	}
	switch strings.ToLower(ref.APIGroup) {
	case "":
		return resource == "secrets" || resource == "serviceaccounts" && subresource == "token"
	case "authentication.k8s.io":
		return resource == "tokenreviews"
	case "activity.miloapis.com":
		switch resource {
		case "auditlogqueries", "activityqueries", "eventqueries", "policypreviews":
			return true
		}
	case "identity.miloapis.com":
		return resource == "machineaccountkeys" || resource == "serviceaccountkeys"
	case "notification.miloapis.com":
		return resource == "emails"
	}
	return false
}

// withoutQuery drops the query string from a request URI. A dry run stays
// marked as one, because it changed nothing.
func withoutQuery(uri string) string {
	path, query, _ := strings.Cut(uri, "?")
	params, _ := url.ParseQuery(query)
	if slices.ContainsFunc(params["dryRun"], func(v string) bool { return v != "" }) {
		return path + "?dryRun=All"
	}
	return path
}

func keepsAnnotation(key string) bool {
	return slices.Contains(keptAnnotations, key) ||
		slices.ContainsFunc(keptAnnotationPrefixes, func(prefix string) bool { return strings.HasPrefix(key, prefix) })
}
