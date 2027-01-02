package processor

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	auditv1 "k8s.io/apiserver/pkg/apis/audit/v1"
)

// safeFields lists, per kind, the fields whose values may be shown in an
// activity's changes. A value under any other field, or in a kind not listed
// here, reads [hidden], whatever it looks like.
//
// To add a field, write its path from the top of the object with [] after a
// list ("spec.containers[].image" matches every item, however the change
// addresses it). A path covers that one value and nothing beneath it. There
// is no wildcard for map keys: name each key.
//
// The bar: everyone who can read a project's activity will see the old and
// new values, so the field's meaning, not today's values, must rule out
// secrets and personal data. Check the API type before adding one. Good:
// enums, booleans, counts, ports, quantities, durations, container images,
// host names, references to other objects by name, and item names the API
// validates as a DNS label or port name. Leave out free text and
// display names, labels and annotations, header names and values, URL paths
// and URLs (unless the API rejects credentials, path and query), DNS record
// contents, env, command and args, open-ended config maps, and email
// addresses. When unsure, leave it out: the change still shows, without its
// values.
//
// This only ever narrows what is shown: a listed field is still hidden when
// its key names a credential (see pathState) or its value has an unsafe shape
// (see safeScalar). A field under such a key can't be shown by listing it.
var safeFields = map[resourceKey][]string{
	{"compute.datumapis.com", "workloads"}: slices.Concat(
		under("spec.placements[]",
			"cityCodes[]",
			"locations[].name",
			"name",
			"scaleSettings.instanceManagementPolicy",
			"scaleSettings.maxReplicas",
			"scaleSettings.metrics[].resource.name",
			"scaleSettings.metrics[].resource.target.averageUtilization",
			"scaleSettings.metrics[].resource.target.averageValue",
			"scaleSettings.metrics[].resource.target.value",
			"scaleSettings.minReplicas",
		),
		under("spec.template.spec.networkInterfaces[]",
			"addresses[].class",
			"ipFamilies[]",
			"name",
			"network.name",
			"network.namespace",
			"reclaimPolicy",
		),
		under("spec.template.spec.runtime",
			"class",
			"resources.instanceType",
			"resources.requests.cpu",
			"resources.requests.memory",
			"sandbox.containers[].envFrom[].configMapRef.name",
			"sandbox.containers[].envFrom[].configMapRef.optional",
			"sandbox.containers[].envFrom[].secretRef.name",
			"sandbox.containers[].envFrom[].secretRef.optional",
			"sandbox.containers[].image",
			"sandbox.containers[].name",
			"sandbox.containers[].ports[].name",
			"sandbox.containers[].ports[].port",
			"sandbox.containers[].ports[].protocol",
			"sandbox.containers[].resources.limits.cpu",
			"sandbox.containers[].resources.limits.memory",
			"sandbox.containers[].securityContext.allowPrivilegeEscalation",
			"sandbox.containers[].securityContext.capabilities.add[]",
			"sandbox.containers[].securityContext.capabilities.drop[]",
			"sandbox.containers[].securityContext.seccompProfile.type",
			"sandbox.containers[].volumeAttachments[].name",
			"terminationGracePeriodSeconds",
			"virtualMachine.ports[].name",
			"virtualMachine.ports[].port",
			"virtualMachine.ports[].protocol",
			"virtualMachine.volumeAttachments[].name",
		),
		under("spec.template.spec.volumes[]",
			"configMap.name",
			"disk.template.spec.populator.filesystem.type",
			"disk.template.spec.populator.image.name",
			"disk.template.spec.resources.requests.storage",
			"disk.template.spec.type",
			"name",
			"secret.secretName",
		),
	),

	{"networking.datumapis.com", "httpproxies"}: slices.Concat(
		[]string{
			"spec.healthCheck.passive.baseEjectionTime",
			"spec.healthCheck.passive.consecutive5xxErrors",
			"spec.healthCheck.passive.maxEjectionPercent",
			"spec.hostnames[]",
			"spec.loadBalancer.consistentHash.type",
			"spec.loadBalancer.type",
			"spec.rules[].backends[].connector.name",
			// Validation rejects credentials, path, query and fragment.
			"spec.rules[].backends[].endpoint",
			"spec.rules[].backends[].instance.name",
			"spec.rules[].backends[].instance.port",
			"spec.rules[].backends[].networkService.name",
			"spec.rules[].backends[].networkService.port",
			"spec.rules[].backends[].tls.hostname",
			"spec.rules[].backends[].weight",
			"spec.rules[].name",
			"spec.rules[].timeouts.backendRequest",
			"spec.rules[].timeouts.request",
		},
		under("spec.rules[].backends[].filters[]", routeFilterFields...),
		under("spec.rules[].filters[]", routeFilterFields...),
		under("spec.rules[].matches[]", routeMatchFields...),
	),
	{"networking.datumapis.com", "domains"}: {
		"spec.domainName",
	},
	{"networking.datumapis.com", "connectors"}: {
		"spec.capabilities[].connectTCP.disabled",
		"spec.capabilities[].type",
		"spec.connectorClassName",
	},
	{"networking.datumapis.com", "connectoradvertisements"}: {
		"spec.connectorRef.name",
		"spec.layer4[].services[].ports[].port",
		"spec.layer4[].services[].ports[].protocol",
	},
	// Claim paths and values describe tokens, so they stay hidden.
	{"networking.datumapis.com", "networkaccessrules"}: {
		"spec.claims[].operator",
		"spec.disabled",
		"spec.issuerRef.name",
		"spec.networkRef.name",
	},
	{"networking.datumapis.com", "trafficprotectionpolicies"}: slices.Concat(
		[]string{
			"spec.mode",
			"spec.ruleSets[].owaspCoreRuleSet.paranoiaLevels.blocking",
			"spec.ruleSets[].owaspCoreRuleSet.paranoiaLevels.detection",
			"spec.ruleSets[].owaspCoreRuleSet.ruleExclusions.idRanges[]",
			"spec.ruleSets[].owaspCoreRuleSet.ruleExclusions.ids[]",
			"spec.ruleSets[].owaspCoreRuleSet.ruleExclusions.tags[]",
			"spec.ruleSets[].owaspCoreRuleSet.scoreThresholds.inbound",
			"spec.ruleSets[].owaspCoreRuleSet.scoreThresholds.outbound",
			"spec.ruleSets[].type",
			"spec.samplingPercentage",
		},
		under("spec.targetRefs[]", policyTargetFields...),
	),

	{"gateway.networking.k8s.io", "gateways"}: slices.Concat(
		[]string{
			"spec.addresses[].type",
			"spec.allowedListeners.namespaces.from",
			"spec.gatewayClassName",
			"spec.listeners[].allowedRoutes.kinds[].group",
			"spec.listeners[].allowedRoutes.kinds[].kind",
			"spec.listeners[].allowedRoutes.namespaces.from",
			"spec.listeners[].hostname",
			"spec.listeners[].name",
			"spec.listeners[].port",
			"spec.listeners[].protocol",
			"spec.listeners[].tls.mode",
		},
		under("spec.listeners[].tls.certificateRefs[]", objectRefFields...),
	),
	{"gateway.networking.k8s.io", "httproutes"}: slices.Concat(
		[]string{
			"spec.hostnames[]",
			"spec.parentRefs[].port",
			"spec.parentRefs[].sectionName",
			"spec.rules[].backendRefs[].port",
			"spec.rules[].backendRefs[].weight",
			"spec.rules[].name",
			"spec.rules[].retry.attempts",
			"spec.rules[].retry.backoff",
			"spec.rules[].retry.codes[]",
			"spec.rules[].sessionPersistence.absoluteTimeout",
			"spec.rules[].sessionPersistence.idleTimeout",
			"spec.rules[].sessionPersistence.type",
			"spec.rules[].timeouts.backendRequest",
			"spec.rules[].timeouts.request",
		},
		under("spec.parentRefs[]", objectRefFields...),
		under("spec.rules[].backendRefs[]", objectRefFields...),
		under("spec.rules[].backendRefs[].filters[]", routeFilterFields...),
		under("spec.rules[].filters[]", routeFilterFields...),
		under("spec.rules[].matches[]", routeMatchFields...),
	),
	{"gateway.networking.k8s.io", "backendtlspolicies"}: slices.Concat(
		[]string{
			"spec.validation.caCertificateRefs[].group",
			"spec.validation.caCertificateRefs[].kind",
			"spec.validation.caCertificateRefs[].name",
			"spec.validation.hostname",
			"spec.validation.subjectAltNames[].hostname",
			"spec.validation.subjectAltNames[].type",
			"spec.validation.wellKnownCACertificates",
		},
		under("spec.targetRefs[]", policyTargetFields...),
	),
	// Only what the policy applies to and CORS basics: the authentication and
	// authorization settings stay hidden.
	{"gateway.envoyproxy.io", "securitypolicies"}: slices.Concat(
		[]string{
			"spec.cors.allowMethods[]",
			"spec.cors.maxAge",
			"spec.mergeType",
			"spec.targetSelectors[].group",
			"spec.targetSelectors[].kind",
		},
		under("spec.targetRefs[]", policyTargetFields...),
	),

	{"dns.networking.miloapis.com", "dnszones"}: {
		"spec.dnsZoneClassName",
		"spec.domainName",
		"spec.visibility",
	},
	// Record contents stay hidden: TXT records hold verification secrets.
	{"dns.networking.miloapis.com", "dnsrecordsets"}: {
		"spec.dnsZoneRef.name",
		"spec.recordType",
		"spec.records[].ttl",
	},

	// Contact details are personal data.
	{"resourcemanager.miloapis.com", "organizations"}: {
		"spec.emailDomainJoining.domains[]",
		"spec.emailDomainJoining.roles[].name",
		"spec.emailDomainJoining.roles[].namespace",
		"spec.type",
	},
	// userRef.name is left out: see policybindings.
	{"resourcemanager.miloapis.com", "organizationmemberships"}: {
		"spec.organizationRef.name",
		"spec.roles[].name",
		"spec.roles[].namespace",
	},
	{"resourcemanager.miloapis.com", "projects"}: {
		"spec.ownerRef.kind",
		"spec.ownerRef.name",
	},

	{"iam.miloapis.com", "policybindings"}: {
		"spec.resourceSelector.resourceKind.apiGroup",
		"spec.resourceSelector.resourceKind.kind",
		"spec.resourceSelector.resourceRef.apiGroup",
		"spec.resourceSelector.resourceRef.kind",
		"spec.resourceSelector.resourceRef.name",
		"spec.resourceSelector.resourceRef.namespace",
		"spec.roleRef.name",
		"spec.roleRef.namespace",
		"spec.subjects[].kind",
		// For groups and service accounts. A user's name is its id, a number
		// too long to pass safeScalar, so it still reads [hidden].
		"spec.subjects[].name",
		"spec.subjects[].namespace",
	},
	{"iam.miloapis.com", "roles"}: {
		"spec.includedPermissions[]",
		"spec.inheritedRoles[].name",
		"spec.inheritedRoles[].namespace",
		"spec.launchStage",
	},
	// userRef.name is left out: see policybindings.
	{"iam.miloapis.com", "groupmemberships"}: {
		"spec.groupRef.name",
		"spec.groupRef.namespace",
	},
	{"iam.miloapis.com", "serviceaccounts"}: {
		"spec.state",
	},
	// The invited person's email and name are personal data.
	{"iam.miloapis.com", "userinvitations"}: {
		"spec.roles[].name",
		"spec.roles[].namespace",
		"spec.state",
	},

	// Contact and tax details stay hidden.
	{"billing.miloapis.com", "billingaccounts"}: {
		"spec.currencyCode",
		"spec.defaultForNewProjects",
		"spec.defaultPaymentMethodRef.name",
		"spec.paymentTerms.invoiceFrequency",
	},
	{"billing.miloapis.com", "billingaccountbindings"}: {
		"spec.billingAccountRef.name",
		"spec.projectRef.name",
	},
	{"billing.miloapis.com", "paymentmethods"}: {
		"spec.billingAccountRef.name",
		"spec.collection",
		"spec.paymentMethodClassRef.name",
	},

	{"apps", "deployments"}: slices.Concat(
		[]string{
			"spec.paused",
			"spec.replicas",
			"spec.strategy.rollingUpdate.maxSurge",
			"spec.strategy.rollingUpdate.maxUnavailable",
			"spec.strategy.type",
		},
		podTemplateFields,
	),
	{"apps", "statefulsets"}: slices.Concat(
		[]string{
			"spec.podManagementPolicy",
			"spec.replicas",
			"spec.updateStrategy.type",
		},
		podTemplateFields,
	),
	{"apps", "daemonsets"}: slices.Concat(
		[]string{
			"spec.updateStrategy.rollingUpdate.maxSurge",
			"spec.updateStrategy.rollingUpdate.maxUnavailable",
			"spec.updateStrategy.type",
		},
		podTemplateFields,
	),
	{"", "services"}: {
		"spec.ports[].name",
		"spec.ports[].nodePort",
		"spec.ports[].port",
		"spec.ports[].protocol",
		"spec.ports[].targetPort",
		"spec.type",
	},
}

// Fields of types that several kinds embed.
var (
	// objectRefFields are the fields of a Gateway API object reference.
	objectRefFields = []string{"group", "kind", "name", "namespace"}
	// policyTargetFields are the fields of a Gateway API policy target.
	policyTargetFields = []string{"group", "kind", "name", "sectionName"}
	// routeMatchFields are the fields of a Gateway API HTTPRouteMatch, without
	// the path, header and query values it matches.
	routeMatchFields = []string{"method", "path.type"}
	// routeFilterFields are the fields of a Gateway API HTTPRouteFilter,
	// without header values and paths.
	routeFilterFields = []string{
		"extensionRef.group",
		"extensionRef.kind",
		"extensionRef.name",
		"requestMirror.backendRef.name",
		"requestMirror.backendRef.namespace",
		"requestMirror.backendRef.port",
		"requestMirror.percent",
		"requestRedirect.hostname",
		"requestRedirect.port",
		"requestRedirect.scheme",
		"requestRedirect.statusCode",
		"type",
		"urlRewrite.hostname",
	}
	// podTemplateFields are the fields of a pod template's containers and
	// volumes.
	podTemplateFields = slices.Concat(
		[]string{"spec.template.spec.volumes[].name"},
		under("spec.template.spec.containers[]", containerFields...),
		under("spec.template.spec.initContainers[]", containerFields...),
	)
	containerFields = []string{
		"image",
		"name",
		"ports[].containerPort",
		"ports[].name",
		"ports[].protocol",
		"resources.limits.cpu",
		"resources.limits.memory",
		"resources.requests.cpu",
		"resources.requests.memory",
		"volumeMounts[].name",
	}
)

// under returns the fields with a path in front of each.
func under(prefix string, fields ...string) []string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i] = prefix + "." + f
	}
	return out
}

// resourceKey names a kind the way audit events do: its API group ("" for the
// core group) and plural resource name.
type resourceKey struct{ group, resource string }

// fieldNode is a position in a kind's safe fields. A nil node is a position
// with no safe field at or below it.
type fieldNode struct {
	// listed: a scalar here may be shown.
	listed bool
	keys   map[string]*fieldNode
	items  *fieldNode
}

// child returns the node one path segment further down. Every item of a list
// shares one node.
func (n *fieldNode) child(seg pathSeg) *fieldNode {
	switch {
	case n == nil:
		return nil
	case seg.kind == segKey:
		return n.keys[seg.key]
	}
	return n.items
}

// safeFieldTrees is safeFields compiled. Malformed patterns are left out, so
// they show nothing; TestSafeFieldsTable fails on them.
var safeFieldTrees, _ = compileSafeFields(safeFields)

// safeFieldsFor returns the safe fields of an audited object, or nil when its
// kind is unknown.
func safeFieldsFor(ref *auditv1.ObjectReference) *fieldNode {
	if ref == nil {
		return nil
	}
	group := ref.APIGroup
	if group == "core" {
		group = ""
	}
	return safeFieldTrees[resourceKey{group, ref.Resource}]
}

func compileSafeFields(table map[resourceKey][]string) (map[resourceKey]*fieldNode, error) {
	trees := make(map[resourceKey]*fieldNode, len(table))
	var errs []error
	for key, patterns := range table {
		root := &fieldNode{}
		for _, p := range patterns {
			if err := root.add(p); err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", key.group, key.resource, err))
			}
		}
		trees[key] = root
	}
	return trees, errors.Join(errs...)
}

var fieldPatternRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(?:\[\])*(?:\.[A-Za-z][A-Za-z0-9]*(?:\[\])*)*$`)

// add lists the field a pattern names.
func (n *fieldNode) add(pattern string) error {
	if !fieldPatternRE.MatchString(pattern) {
		return fmt.Errorf("malformed field pattern %q", pattern)
	}
	for _, part := range strings.Split(pattern, ".") {
		key := strings.TrimRight(part, "[]")
		if n.keys == nil {
			n.keys = map[string]*fieldNode{}
		}
		if n.keys[key] == nil {
			n.keys[key] = &fieldNode{}
		}
		n = n.keys[key]
		for range strings.Count(part, "[]") {
			if n.items == nil {
				n.items = &fieldNode{}
			}
			n = n.items
		}
	}
	if n.listed {
		return fmt.Errorf("duplicate field pattern %q", pattern)
	}
	n.listed = true
	return nil
}
