/*
Copyright 2026 Dan Molik.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

const (
	// haganeImageRepo is Hagane's release image, tagged by spec.version.
	haganeImageRepo = "ghcr.io/hyperspike/hagane"
	// haganePostgresImage is Hagane's CloudNativePG image: CloudNativePG's
	// standard image with pgGraph and the statement extensions.
	haganePostgresImage = "ghcr.io/hyperspike/hagane-postgres:18"
	// gitdbRegistry holds gitdb's images, gitdb-<component>:<version>.
	gitdbRegistry = "ghcr.io/hyperspike"
	// gitdbTrustDomain is the trust domain of gitdb's spiffe:// identities.
	gitdbTrustDomain = "gitdb"

	haganeHTTPPort    = 8080
	haganeMetricsPort = 9090
	haganeAuthzPort   = 9443
	gitdbHTTPSPort    = 8443
	gitdbSSHPort      = 2222
	gitdbAPIPort      = 9443
	gitdbMetricsPort  = 9090

	// The databases and roles of a Hagane's cluster.
	haganeDatabase        = "hagane"
	haganeSignalsDatabase = "hagane_signals"
	gitdbDatabase         = "gitdb"
	haganeOwnerRole       = "hagane_owner"
	haganeAppRole         = "hagane_app"
	gitdbMigratorRole     = "gitdb_migrator"
	gitdbOwnerRole        = "gitdb_owner"
)

// haganeLabels are the labels of a Hagane's objects of component.
func haganeLabels(h *hyperv1.Hagane, component string) map[string]string {
	return map[string]string{
		appNameLabel:                  haganeApp,
		appInstanceLabel:              h.Name,
		"app.kubernetes.io/component": component,
		appPartOfLabel:                haganeApp,
	}
}

// haganeSelector selects the pods of one component of a Hagane.
func haganeSelector(h *hyperv1.Hagane, component string) map[string]string {
	return map[string]string{
		appInstanceLabel:              h.Name,
		"app.kubernetes.io/component": component,
		appPartOfLabel:                haganeApp,
	}
}

// haganeHost is the host of spec.ingress or spec.gateway, lowercased.
func haganeHost(h *hyperv1.Hagane) string {
	switch {
	case h.Spec.Ingress != nil:
		return strings.ToLower(h.Spec.Ingress.Host)
	case h.Spec.Gateway != nil:
		return strings.ToLower(h.Spec.Gateway.Host)
	}
	return ""
}

// haganeURL is Hagane's external address, HAGANE_BASE_URL. gitdb accepts
// an http issuer only on localhost, so it is always https.
func haganeURL(h *hyperv1.Hagane) string {
	if host := haganeHost(h); host != "" {
		return "https://" + host
	}
	return ""
}

// haganeImage is spec.image, or the release image of spec.version.
func haganeImage(h *hyperv1.Hagane) string {
	if h.Spec.Image != "" {
		return h.Spec.Image
	}
	return defaultImage(haganeImageRepo + ":" + h.Spec.Version)
}

// gitdbImage is the image of a gitdb component.
func gitdbImage(h *hyperv1.Hagane, component string) string {
	reg := h.Spec.Gitdb.Registry
	ref := fmt.Sprintf("%s/gitdb-%s:%s", gitdbRegistry, component, h.Spec.Gitdb.Version)
	if reg != "" {
		return fmt.Sprintf("%s/gitdb-%s:%s", strings.TrimSuffix(reg, "/"), component, h.Spec.Gitdb.Version)
	}
	return defaultImage(ref)
}

func haganeReplicas(h *hyperv1.Hagane) int32 {
	if h.Spec.Replicas != nil {
		return *h.Spec.Replicas
	}
	return 1
}

func gitdbNodes(h *hyperv1.Hagane) int32 {
	if haganePod(h) {
		return 1
	}
	if h.Spec.Gitdb.Replicas > 0 {
		return h.Spec.Gitdb.Replicas
	}
	return 3
}

func gitdbRouters(h *hyperv1.Hagane) int32 {
	if h.Spec.Gitdb.Routers > 0 {
		return h.Spec.Gitdb.Routers
	}
	if gitdbNodes(h) == 1 {
		return 1
	}
	return 2
}

// gitdbReconcilers is 2, as gitdb's chart has it, or 1 on a single node.
func gitdbReconcilers(h *hyperv1.Hagane) int32 {
	if gitdbNodes(h) == 1 {
		return 1
	}
	return 2
}

// haganeSize is q, or 10Gi.
func haganeSize(q *resource.Quantity) resource.Quantity {
	if q != nil && !q.IsZero() {
		return *q
	}
	return resource.MustParse("10Gi")
}

// Names of a Hagane's objects.
func haganeDBCluster(h *hyperv1.Hagane) string { return h.Name + "-db" }
func haganeDBHost(h *hyperv1.Hagane) string {
	return haganeDBCluster(h) + "-rw." + h.Namespace + ".svc"
}
func haganeDBServerCA(h *hyperv1.Hagane) string { return haganeDBCluster(h) + "-ca" }
func haganeValkey(h *hyperv1.Hagane) string     { return h.Name + "-valkey" }

// haganeValkeyOn is whether the install runs a Valkey for Hagane.
func haganeValkeyOn(h *hyperv1.Hagane) bool         { return h.Spec.Valkey != nil }
func haganeCA(h *hyperv1.Hagane) string             { return h.Name + "-ca" }
func haganeSelfSigned(h *hyperv1.Hagane) string     { return h.Name + "-selfsigned" }
func haganePGClientCA(h *hyperv1.Hagane) string     { return h.Name + "-pg-client-ca" }
func haganePGClient(h *hyperv1.Hagane) string       { return h.Name + "-pg-client" }
func haganeReplicationTLS(h *hyperv1.Hagane) string { return haganeDBCluster(h) + "-replication" }
func haganeDBSecret(h *hyperv1.Hagane) string       { return h.Name + "-db" }
func haganeKeySecret(h *hyperv1.Hagane) string      { return h.Name + "-secrets-key" }
func haganeAuthz(h *hyperv1.Hagane) string          { return h.Name + "-authz" }
func haganeBlobs(h *hyperv1.Hagane) string          { return h.Name + "-blobs" }
func gitdbName(h *hyperv1.Hagane, part string) string {
	return h.Name + "-gitdb-" + part
}

// haganeVersionSuffix names a Job for one image: a short hash, since a
// version may hold characters names can't.
func haganeVersionSuffix(image string) string { return shortHash([]byte(image))[:10] }

// haganeIssuerPort serves Hagane's JWKS over TLS to gitdb's routers
// (HAGANE_ISSUER_LISTEN), on the authz Service and certificate, as
// haganeIssuerPortName.
const (
	haganeIssuerPort     = 9444
	haganeIssuerPortName = "issuer"
)

// Words the install's objects share with the rest of the package.
const (
	appPartOfLabel    = "app.kubernetes.io/part-of"
	portMetrics       = "metrics"
	pgOff             = "off"
	kindRole          = "Role"
	certManagerGroup  = "cert-manager.io"
	fieldName         = "name"
	fieldKey          = "key"
	fieldStorage      = "storage"
	gitdbOperatorPart = "operator"
	haganeApp         = "hagane"
	schemePostgres    = "postgres"
	resSecrets        = "secrets"
	portSSH           = "ssh"
	fieldToken        = "token"
	verbWatch         = "watch"
	verbPatch         = "patch"
	verbUpdate        = "update"
)
