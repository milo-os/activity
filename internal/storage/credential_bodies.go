package storage

import (
	"strings"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

// Admission records the patches it applied to a request under this prefix.
const admissionPatchAnnotationPrefix = "patch.webhook.admission.k8s.io/"

// omitCredentialBodies removes what a request sent and received from an event
// about a resource that holds credentials. Access to the audit log does not
// include access to those resources, whatever level the audit policy recorded.
func omitCredentialBodies(event *auditv1.Event) {
	if !holdsCredentials(event.ObjectRef) {
		return
	}
	event.RequestObject, event.ResponseObject = nil, nil
	for key := range event.Annotations {
		if strings.HasPrefix(key, admissionPatchAnnotationPrefix) {
			delete(event.Annotations, key)
		}
	}
}

func holdsCredentials(ref *auditv1.ObjectReference) bool {
	if ref == nil {
		return false
	}
	switch ref.APIGroup {
	case "":
		return ref.Resource == "secrets" || ref.Resource == "serviceaccounts" && ref.Subresource == "token"
	case "identity.miloapis.com":
		return ref.Resource == "machineaccountkeys" || ref.Resource == "serviceaccountkeys"
	}
	return false
}
