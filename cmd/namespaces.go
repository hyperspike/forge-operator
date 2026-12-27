package main

import (
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/cache"

	"hyperspike.io/forge-operator/internal/controller"
)

// certManagerNamespace is where the operator looks up cert-manager's
// controller pods; it must be in the cache whenever the watch is restricted.
const certManagerNamespace = "cert-manager"

// cacheNamespaces turns a comma-separated namespace list into the manager
// cache's DefaultNamespaces. An empty list returns nil, which watches every
// namespace. A restricted list always includes the cert-manager namespace,
// and the operator's own (operator, when known), where it claims rook
// backup buckets.
func cacheNamespaces(list, operator string) map[string]cache.Config {
	var namespaces map[string]cache.Config
	for ns := range strings.SplitSeq(list, ",") {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			continue
		}
		if namespaces == nil {
			namespaces = map[string]cache.Config{}
		}
		namespaces[ns] = cache.Config{}
	}
	if namespaces != nil {
		namespaces[certManagerNamespace] = cache.Config{}
		if operator != "" {
			namespaces[operator] = cache.Config{}
		}
	}
	return namespaces
}

// runnerWebhookHost returns the host of the runner webhook URL, empty when
// there is none. When the host names a Service and the cache is restricted,
// it adds the Service's namespace: the forge reconciler reads and watches
// that Service for the ClusterIPs Gitea 28 has to allow.
func runnerWebhookHost(url string, namespaces map[string]cache.Config) (string, error) {
	if url == "" {
		return "", nil
	}
	host, err := controller.WebhookHost(url)
	if err != nil {
		return "", err
	}
	if svc, ok := controller.WebhookService(host); ok && namespaces != nil {
		namespaces[svc.Namespace] = cache.Config{}
	}
	return host, nil
}

// watchedNamespaces are the names in a restricted cache's namespaces, or
// nil for a cache that watches every namespace.
func watchedNamespaces(namespaces map[string]cache.Config) map[string]bool {
	if namespaces == nil {
		return nil
	}
	out := make(map[string]bool, len(namespaces))
	for ns := range namespaces {
		out[ns] = true
	}
	return out
}
