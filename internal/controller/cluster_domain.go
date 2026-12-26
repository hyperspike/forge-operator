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
	"bufio"
	"os"
	"strings"
)

// resolvConfPath is the file the operator's own DNS search domains are read
// from; tests point it elsewhere.
var resolvConfPath = "/etc/resolv.conf"

// defaultClusterDomain is Kubernetes' default cluster domain.
const defaultClusterDomain = "cluster.local"

// fallbackClusterDomain is the cluster domain when neither a spec nor
// cert-manager names it: $CLUSTER_DOMAIN, else the domain in the operator
// pod's DNS search list, else cluster.local.
func fallbackClusterDomain() string {
	if d := os.Getenv("CLUSTER_DOMAIN"); d != "" {
		return d
	}
	if d, ok := searchListDomain(resolvConfPath); ok {
		return d
	}
	return defaultClusterDomain
}

// searchListDomain reads the cluster domain from the search line of the
// resolv.conf at path. The kubelet writes "<namespace>.svc.<domain>
// svc.<domain> <domain>" for a pod on the cluster's DNS, so the domain is
// what follows the entry's "svc.". A file without that entry, such as a
// workstation's, names none.
func searchListDomain(path string) (string, bool) {
	f, err := os.Open(path) // #nosec G304 -- resolvConfPath, not user input
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) == 0 || fields[0] != "search" {
			continue
		}
		for _, d := range fields[1:] {
			if domain, ok := strings.CutPrefix(strings.TrimSuffix(d, "."), "svc."); ok && domain != "" {
				return domain, true
			}
		}
	}
	return "", false
}

// clusterNameservers are the nameservers in the operator pod's resolv.conf
// when it is on the cluster's DNS: when its search list names the cluster
// domain, as the kubelet writes for a ClusterFirst pod. Every such pod gets
// the same cluster DNS address. None for a workstation's resolv.conf, or a
// pod on its node's DNS.
func clusterNameservers(path string) []string {
	if _, ok := searchListDomain(path); !ok {
		return nil
	}
	f, err := os.Open(path) // #nosec G304 -- resolvConfPath, not user input
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var servers []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		if fields := strings.Fields(s.Text()); len(fields) == 2 && fields[0] == "nameserver" {
			servers = append(servers, fields[1])
		}
	}
	return servers
}
