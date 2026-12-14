package civo

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"

	"github.com/civo/civogo"
)

const (
	// status for Civo load balancer
	statusAvailable = "available"

	// annotationCivoClusterID is the annotation specifying the CivoCluster ID.
	annotationCivoClusterID = "kubernetes.civo.com/cluster-id"

	// annotationCivoFirewallID is the annotation specifying the CivoFirewall ID.
	annotationCivoFirewallID = "kubernetes.civo.com/firewall-id"

	// annotationCivoLoadBalancerMaxConcurrentRequests is the annotation specifying the max number of concurrent requests a CivoLoadBalancer can afford
	annotationCivoLoadBalancerMaxConcurrentRequests = "kubernetes.civo.com/max-concurrent-requests"

	// annotationCivoLoadBalancerEnableProxyProtocol is the annotation specifying whether PROXY protocol should be enabled.
	annotationCivoLoadBalancerEnableProxyProtocol = "kubernetes.civo.com/loadbalancer-enable-proxy-protocol"

	// annotationCivoLoadBalancerID is the annotation specifying the CivoLoadbalancer ID.
	annotationCivoLoadBalancerID = "kubernetes.civo.com/loadbalancer-id"

	// annotationCivoLoadBalancerName is the annotation specifying the CivoLoadbalancer name.
	annotationCivoLoadBalancerName = "kubernetes.civo.com/loadbalancer-name"

	// annotationCivoLoadBalancerAlgorithm is the annotation specifying the CivoLoadbalancer algorith.
	annotationCivoLoadBalancerAlgorithm = "kubernetes.civo.com/loadbalancer-algorithm"

	// annotationCivoIPv4 is the annotation specifying the reserved IP.
	annotationCivoIPv4 = "kubernetes.civo.com/ipv4-address"

	// annotationProtocol is the annotation used to specify the protocol for the load balancer
	annotationCivoProtocol = "kubernetes.civo.com/protocol"

	// annotationServerTimeout is the annotation used to specify the server timeout for the load balancer
	annotationServerTimeout = "kubernetes.civo.com/server-timeout"

	// annotationClientTimeout is the annotation used to specify the client timeout for the load balancer
	annotationClientTimeout = "kubernetes.civo.com/client-timeout"
)

type loadbalancer struct {
	client *clients
}

// newLoadbalancers returns a cloudprovider.LoadBalancer whose concrete type is a *loadbalancer.
func newLoadBalancers(c *clients) cloudprovider.LoadBalancer {
	return &loadbalancer{
		client: c,
	}
}

// TODO: Break this up into different interfaces (LB, etc) when we have more than one type of service
// GetLoadBalancer returns whether the specified load balancer exists, and
// if so, what its status is.
// Implementations must treat the *v1.Service parameter as read-only and not modify it.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (l *loadbalancer) GetLoadBalancer(ctx context.Context, clusterName string, service *v1.Service) (*v1.LoadBalancerStatus, bool, error) {
	civolb, err := getLoadBalancer(ctx, l.client.civoClient, l.client.kclient, clusterName, service)
	if err != nil {
		if strings.Contains(err.Error(), string(civogo.ZeroMatchesError)) || strings.Contains(err.Error(), string(civogo.DatabaseLoadBalancerNotFoundError)) {
			return nil, false, nil
		}
		klog.Errorf("Unable to get loadbalancer, error: %v", err)
		return nil, false, err
	}

	return &v1.LoadBalancerStatus{
		Ingress: []v1.LoadBalancerIngress{
			{
				IP: civolb.PublicIP,
			},
		},
	}, true, nil
}

// GetLoadBalancerName returns the name of the load balancer. Implementations must treat the
// *v1.Service parameter as read-only and not modify it.
func (*loadbalancer) GetLoadBalancerName(_ context.Context, clusterName string, service *v1.Service) string {
	return service.Annotations[annotationCivoLoadBalancerName]
}

// EnsureLoadBalancer creates a new load balancer 'name', or updates the existing one. Returns the status of the balancer
// Implementations must treat the *v1.Service and *v1.Node
// parameters as read-only and not modify them.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (l *loadbalancer) EnsureLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node) (*v1.LoadBalancerStatus, error) {
	civolb, err := getLoadBalancer(ctx, l.client.civoClient, l.client.kclient, clusterName, service)
	if err != nil && !strings.Contains(err.Error(), string(civogo.ZeroMatchesError)) && !strings.Contains(err.Error(), string(civogo.DatabaseLoadBalancerNotFoundError)) {
		klog.Errorf("Unable to create loadbalancer, error: %v", err)
		return nil, err
	}

	// CivoLB has been found
	if err == nil {
		ul, err := l.updateLBConfig(civolb, service, nodes)
		if err != nil {
			klog.Errorf("Unable to update loadbalancer, error: %v", err)
			return nil, err
		}
		if err := errNodesWithoutAddress(nodes); err != nil {
			return nil, err
		}

		return lbStatusFor(ul)
	}

	err = createLoadBalancer(ctx, clusterName, service, nodes, l.client.civoClient, l.client.kclient)
	if err != nil {
		return nil, err
	}

	civolb, err = getLoadBalancer(ctx, l.client.civoClient, l.client.kclient, clusterName, service)
	if err != nil && !strings.Contains(err.Error(), string(civogo.ZeroMatchesError)) {
		klog.Errorf("Unable to get loadbalancer, error: %v", err)
		return nil, err
	}
	if err := errNodesWithoutAddress(nodes); err != nil {
		return nil, err
	}

	return lbStatusFor(civolb)
}

func (l *loadbalancer) updateLBConfig(civolb *civogo.LoadBalancer, service *v1.Service, nodes []*v1.Node) (*civogo.LoadBalancer, error) {
	lbuc := civogo.LoadBalancerUpdateConfig{
		ExternalTrafficPolicy: string(service.Spec.ExternalTrafficPolicy),
		Region:                Region,
		ServiceName:           civolb.ServiceName,
	}

	if enableProxyProtocol := getEnableProxyProtocol(service); enableProxyProtocol != "" {
		lbuc.EnableProxyProtocol = enableProxyProtocol
	}
	if algorithm := getAlgorithm(service); algorithm != "" {
		lbuc.Algorithm = algorithm
	}
	if firewallID := getFirewallID(service); firewallID != "" {
		lbuc.FirewallID = firewallID
	}

	if maxConcurrentReq := getMaxConcurrentRequests(service); maxConcurrentReq != "" {
		maxReq, err := strconv.Atoi(maxConcurrentReq)
		if err != nil {
			klog.Errorf("Unable to parse Loadbalancer MaxConcurrentRequests annotation, error: %s", err.Error())
			return nil, err
		}
		lbuc.MaxConcurrentRequests = &maxReq
	}

	if serverTimeout := getServerTimeout(service); serverTimeout != "" {
		if lbuc.LoadBalancerOptions == nil {
			lbuc.LoadBalancerOptions = &civogo.LoadBalancerOptions{
				ServerTimeout: serverTimeout,
			}
		} else {
			lbuc.LoadBalancerOptions.ServerTimeout = serverTimeout
		}
	}

	if clientTimeout := getClientTimeout(service); clientTimeout != "" {
		if lbuc.LoadBalancerOptions == nil {
			lbuc.LoadBalancerOptions = &civogo.LoadBalancerOptions{
				ClientTimeout: clientTimeout,
			}
		} else {
			lbuc.LoadBalancerOptions.ClientTimeout = clientTimeout
		}
	}

	lbuc.Backends = buildBackends(service, nodes)

	if ip := getReservedIPFromAnnotation(service); ip != "" {
		rip, err := l.client.civoClient.FindIP(ip)
		if err != nil {
			klog.Errorf("Unable to find reserved IP, error: %v", err)
			return nil, err
		}

		// this is so that we don't try to reassign the reserved IP to the loadbalancer
		if rip.AssignedTo.ID != civolb.ID {
			_, err = l.client.civoClient.AssignIP(rip.ID, civolb.ID, "loadbalancer", Region)
			if err != nil {
				klog.Errorf("Unable to assign reserved IP, error: %v", err)
				return nil, err
			}
		}
	} else {
		ip, err := findIPWithLBID(l.client.civoClient, civolb.ID)
		if err != nil {
			klog.Errorf("Unable to find IP with loadbalancer ID, error: %v", err)
			return nil, err
		}

		if ip != nil {
			_, err = l.client.civoClient.UnassignIP(ip.ID, Region)
			if err != nil {
				klog.Errorf("Unable to unassign IP, error: %v", err)
				return nil, err
			}
		}
	}

	updatedlb, err := l.client.civoClient.UpdateLoadBalancer(civolb.ID, &lbuc)
	if err != nil {
		klog.Errorf("Unable to update loadbalancer, error: %v", err)
		return nil, err
	}

	return updatedlb, nil

}

// there's no direct way to find if the LB is using a reserved IP. This method lists all the reserved IPs in the account
// and checks if the loadbalancer is using one of them.
func findIPWithLBID(civo civogo.Clienter, lbID string) (*civogo.IP, error) {
	ips, err := civo.ListIPs()
	if err != nil {
		klog.Errorf("Unable to list IPs, error: %v", err)
		return nil, err
	}

	for _, ip := range ips.Items {
		if ip.AssignedTo.ID == lbID {
			return &ip, nil
		}
	}
	return nil, nil
}

func lbStatusFor(civolb *civogo.LoadBalancer) (*v1.LoadBalancerStatus, error) {
	status := &v1.LoadBalancerStatus{
		Ingress: make([]v1.LoadBalancerIngress, 1),
	}

	if civolb.State != statusAvailable {
		klog.Errorf("Loadbalancer is not available, state: %s", civolb.State)
		return nil, fmt.Errorf("loadbalancer is not yet available, current state: %s", civolb.State)
	}

	if civolb.EnableProxyProtocol == "" {
		status.Ingress[0].IP = civolb.PublicIP
	}
	status.Ingress[0].Hostname = fmt.Sprintf("%s.lb.civo.com", civolb.ID)

	return status, nil
}

// UpdateLoadBalancer updates hosts under the specified load balancer.
// Implementations must treat the *v1.Service and *v1.Node
// parameters as read-only and not modify them.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (l *loadbalancer) UpdateLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node) error {
	civolb, err := getLoadBalancer(ctx, l.client.civoClient, l.client.kclient, clusterName, service)
	if err != nil {
		if strings.Contains(err.Error(), string(civogo.ZeroMatchesError)) || strings.Contains(err.Error(), string(civogo.DatabaseLoadBalancerNotFoundError)) {
			return nil
		}
		klog.Errorf("Unable to get loadbalancer, error: %v", err)
		return err
	}

	ulb, err := l.updateLBConfig(civolb, service, nodes)
	if err != nil {
		klog.Errorf("Unable to update loadbalancer, error: %v", err)
		return err
	}

	patcher := newServicePatcher(l.client.kclient, service)
	defer func() { err = patcher.Patch(ctx, err) }()

	if civolb.Algorithm != ulb.Algorithm {
		updateServiceAnnotation(service, annotationCivoLoadBalancerAlgorithm, ulb.Algorithm)
	}
	if civolb.FirewallID != ulb.FirewallID {
		updateServiceAnnotation(service, annotationCivoFirewallID, ulb.FirewallID)
	}
	if civolb.EnableProxyProtocol != ulb.EnableProxyProtocol {
		updateServiceAnnotation(service, annotationCivoLoadBalancerEnableProxyProtocol, ulb.EnableProxyProtocol)
	}
	if civolb.MaxConcurrentRequests != ulb.MaxConcurrentRequests {
		updateServiceAnnotation(service, annotationCivoLoadBalancerMaxConcurrentRequests, fmt.Sprint(ulb.MaxConcurrentRequests))
	}

	if civolb.Options != nil {
		updateServiceAnnotation(service, annotationServerTimeout, civolb.Options.ServerTimeout)
		updateServiceAnnotation(service, annotationClientTimeout, civolb.Options.ClientTimeout)
	}

	return errNodesWithoutAddress(nodes)
}

// EnsureLoadBalancerDeleted deletes the specified load balancer if it
// exists, returning nil if the load balancer specified either didn't exist or
// was successfully deleted.
// This construction is useful because many cloud providers' load balancers
// have multiple underlying components, meaning a Get could say that the LB
// doesn't exist even if some part of it is still laying around.
// Implementations must treat the *v1.Service parameter as read-only and not modify it.
// Parameter 'clusterName' is the name of the cluster as presented to kube-controller-manager
func (l *loadbalancer) EnsureLoadBalancerDeleted(ctx context.Context, clusterName string, service *v1.Service) error {
	civolb, err := getLoadBalancer(ctx, l.client.civoClient, l.client.kclient, clusterName, service)
	if err != nil {
		if strings.Contains(err.Error(), string(civogo.ZeroMatchesError)) || strings.Contains(err.Error(), string(civogo.DatabaseLoadBalancerNotFoundError)) {
			return nil
		}
		klog.Errorf("Unable to get loadbalancer, error: %v", err)
		return err
	}

	_, err = l.client.civoClient.DeleteLoadBalancer(civolb.ID)
	if err != nil {
		klog.Errorf("Unable to delete loadbalancer, error: %v", err)
		return err
	}

	return nil
}

func getLoadBalancerName(clusterName string, service *v1.Service) string {
	return fmt.Sprintf("%s-%s-%s", clusterName, service.Namespace, service.Name)
}

func getLoadBalancer(ctx context.Context, c civogo.Clienter, kclient kubernetes.Interface, clusterName string, service *v1.Service) (*civogo.LoadBalancer, error) {
	var err error
	var civolb *civogo.LoadBalancer
	if id, ok := service.Annotations[annotationCivoLoadBalancerID]; ok {
		civolb, err = c.GetLoadBalancer(id)
	} else if name, ok := service.Annotations[annotationCivoLoadBalancerName]; ok {
		civolb, err = c.GetLoadBalancer(name)
	} else {
		cluster, cerr := c.GetKubernetesCluster(ClusterID)
		if cerr != nil {
			klog.Errorf("Unable to get kubernetes cluster, error: %v", cerr)
			return nil, cerr
		}
		lbName := getLoadBalancerName(cluster.Name, service)
		civolb, err = c.GetLoadBalancer(lbName)
		if err == nil {
			patcher := newServicePatcher(kclient, service)
			defer func() { err = patcher.Patch(ctx, err) }()

			updateServiceAnnotation(service, annotationCivoLoadBalancerID, civolb.ID)
			updateServiceAnnotation(service, annotationCivoLoadBalancerName, civolb.Name)
			updateServiceAnnotation(service, annotationCivoClusterID, ClusterID)
			updateServiceAnnotation(service, annotationCivoFirewallID, civolb.FirewallID)
			updateServiceAnnotation(service, annotationCivoLoadBalancerMaxConcurrentRequests, fmt.Sprint(civolb.MaxConcurrentRequests))
			updateServiceAnnotation(service, annotationCivoLoadBalancerAlgorithm, civolb.Algorithm)
			if civolb.Options != nil {
				updateServiceAnnotation(service, annotationServerTimeout, civolb.Options.ServerTimeout)
				updateServiceAnnotation(service, annotationClientTimeout, civolb.Options.ClientTimeout)
			}
		}
		return civolb, err
	}
	// The loadbalancer-id/loadbalancer-name annotations are user-controlled, so a successful lookup is not proof of
	// ownership. Reject a load balancer that does not belong to this service/cluster.
	if err == nil && !loadBalancerBelongsToService(civolb, service) {
		return nil, fmt.Errorf("load balancer %q does not belong to service %s/%s", civolb.Name, service.Namespace, service.Name)
	}
	return civolb, err
}

// loadBalancerBelongsToService reports whether the resolved load balancer is owned by
// the given service in this cluster. The loadbalancer id/name annotations are
// user-controlled, so a lookup hit alone is insufficient. It checks the rename-stable
// signals: the cluster id (a UUID that survives cluster renames and is always set on
// CCM-managed load balancers) must match this cluster, and the name must end with the
// service's {namespace}-{serviceName} suffix. The cluster-name prefix is intentionally
// not compared, since it changes when the cluster is renamed.
func loadBalancerBelongsToService(civolb *civogo.LoadBalancer, service *v1.Service) bool {
	if civolb.ClusterID != ClusterID {
		return false
	}
	return strings.HasSuffix(civolb.Name, fmt.Sprintf("-%s-%s", service.Namespace, service.Name))
}

func createLoadBalancer(ctx context.Context, clusterName string, service *v1.Service, nodes []*v1.Node, civoClient civogo.Clienter, kclient kubernetes.Interface) error {
	cluster, err := civoClient.GetKubernetesCluster(ClusterID)
	if err != nil {
		klog.Errorf("Unable to get kubernetes cluster, error: %v", err)
		return err
	}
	lbc := civogo.LoadBalancerConfig{
		Name:                  getLoadBalancerName(cluster.Name, service),
		ServiceName:           service.Name,
		ClusterID:             ClusterID,
		NetworkID:             cluster.NetworkID,
		ExternalTrafficPolicy: string(service.Spec.ExternalTrafficPolicy),
		Region:                Region,
	}

	if enableProxyProtocol := getEnableProxyProtocol(service); enableProxyProtocol != "" {
		lbc.EnableProxyProtocol = enableProxyProtocol
	}
	if algorithm := getAlgorithm(service); algorithm != "" {
		lbc.Algorithm = algorithm
	}
	if firewallID := getFirewallID(service); firewallID != "" {
		lbc.FirewallID = firewallID
	}

	if maxConcurrentReq := getMaxConcurrentRequests(service); maxConcurrentReq != "" {
		maxReq, err := strconv.Atoi(maxConcurrentReq)
		if err != nil {
			klog.Errorf("Unable to parse Loadbalancer MaxConcurrentRequests annotation, error: %s", err.Error())
			return err
		}
		lbc.MaxConcurrentRequests = &maxReq
	}

	lbc.Backends = buildBackends(service, nodes)

	lb, err := civoClient.CreateLoadBalancer(&lbc)
	if err != nil {
		return err
	}

	patcher := newServicePatcher(kclient, service)
	defer func() { err = patcher.Patch(ctx, err) }()

	updateServiceAnnotation(service, annotationCivoClusterID, ClusterID)
	updateServiceAnnotation(service, annotationCivoFirewallID, lb.FirewallID)
	updateServiceAnnotation(service, annotationCivoLoadBalancerID, lb.ID)
	updateServiceAnnotation(service, annotationCivoLoadBalancerName, lb.Name)
	updateServiceAnnotation(service, annotationCivoLoadBalancerAlgorithm, lb.Algorithm)
	updateServiceAnnotation(service, annotationCivoLoadBalancerMaxConcurrentRequests, fmt.Sprint(lb.MaxConcurrentRequests))

	if lb.EnableProxyProtocol != "" {
		updateServiceAnnotation(service, annotationCivoLoadBalancerEnableProxyProtocol, lb.EnableProxyProtocol)
	}

	if lb.Options != nil {
		updateServiceAnnotation(service, annotationServerTimeout, lb.Options.ServerTimeout)
		updateServiceAnnotation(service, annotationClientTimeout, lb.Options.ClientTimeout)
	}

	return nil
}

// buildBackends returns one backend per service port and node. Nodes that
// have no address yet (for example a node that joined but was not initialized
// by the cloud node controller) are skipped instead of indexing into an empty
// address list.
func buildBackends(service *v1.Service, nodes []*v1.Node) []civogo.LoadBalancerBackendConfig {
	backends := []civogo.LoadBalancerBackendConfig{}
	for _, port := range service.Spec.Ports {
		for _, node := range nodes {
			ip := nodeBackendIP(node)
			if ip == "" {
				klog.Warningf("Skipping node %s as a load balancer backend: it has no address yet", node.Name)
				continue
			}
			backends = append(backends, civogo.LoadBalancerBackendConfig{
				IP:              ip,
				Protocol:        getProtocol(service, port),
				SourcePort:      port.Port,
				TargetPort:      port.NodePort,
				HealthCheckPort: service.Spec.HealthCheckNodePort,
			})
		}
	}
	return backends
}

// nodeBackendIP returns the node's InternalIP, or its first non-empty address
// when it has no InternalIP, or "" when it has no address at all.
func nodeBackendIP(node *v1.Node) string {
	for _, addr := range node.Status.Addresses {
		if addr.Type == v1.NodeInternalIP && addr.Address != "" {
			return addr.Address
		}
	}
	for _, addr := range node.Status.Addresses {
		if addr.Address != "" {
			return addr.Address
		}
	}
	return ""
}

// errNodesWithoutAddress returns an error naming the nodes that were left out
// of the backends because they have no address yet, or nil when every node has
// one. It is returned after the load balancer has been created or updated with
// the other nodes, so the service controller requeues the service and calls
// EnsureLoadBalancer again with backoff. The cloud node controller sets the
// node addresses in a separate update after the providerID, and an address
// change alone does not trigger a new load balancer host sync, so without the
// retry such a node would stay out until some other change synced the service.
func errNodesWithoutAddress(nodes []*v1.Node) error {
	var missing []string
	for _, node := range nodes {
		if nodeBackendIP(node) == "" {
			missing = append(missing, node.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("nodes without an address were left out of the load balancer backends and will be added on retry: %s", strings.Join(missing, ", "))
}

func updateServiceAnnotation(service *v1.Service, key, value string) {
	if service.ObjectMeta.Annotations == nil {
		service.ObjectMeta.Annotations = make(map[string]string)
	}
	service.ObjectMeta.Annotations[key] = value
}

// getEnableProxyProtocol returns the enableProxyProtocol value from the service annotation.
func getEnableProxyProtocol(service *v1.Service) string {
	epp, ok := service.Annotations[annotationCivoLoadBalancerEnableProxyProtocol]
	if !ok {
		return ""
	}

	return epp
}

// getAlgorithm returns the algorithm value from the service annotation.
func getAlgorithm(service *v1.Service) string {
	return service.Annotations[annotationCivoLoadBalancerAlgorithm]
}

// getReservedIPFromAnnotation returns the reservedIP value from the service annotation.
func getReservedIPFromAnnotation(service *v1.Service) string {
	return service.Annotations[annotationCivoIPv4]
}

// getFirewallID returns the firewallID value from the service annotation.
func getFirewallID(service *v1.Service) string {
	return service.Annotations[annotationCivoFirewallID]
}

// getMaxConcurrentRequests returns the max concurrent requests a CivoLoadbalancer could afford from the service annotation.
func getMaxConcurrentRequests(service *v1.Service) string {
	return service.Annotations[annotationCivoLoadBalancerMaxConcurrentRequests]
}

func getProtocol(svc *v1.Service, port v1.ServicePort) string {
	if svc.Annotations[annotationCivoProtocol] != "" {
		return strings.ToUpper(svc.Annotations[annotationCivoProtocol])
	}
	return string(port.Protocol)
}

func getServerTimeout(svc *v1.Service) string {
	if svc.Annotations[annotationServerTimeout] != "" {
		return svc.Annotations[annotationServerTimeout]
	}

	return svc.Annotations[annotationServerTimeout]
}

func getClientTimeout(svc *v1.Service) string {
	if svc.Annotations[annotationClientTimeout] != "" {
		return svc.Annotations[annotationClientTimeout]
	}

	return svc.Annotations[annotationClientTimeout]
}
