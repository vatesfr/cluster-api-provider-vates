package xomachine

import (
	"context"
	"fmt"

	"github.com/gofrs/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	xok8scommon "github.com/vatesfr/xenorchestra-k8s-common"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

// MachineFailureDomain returns the failure domain the machine is placed in:
// the spec.failureDomain of the owner Machine, set by Cluster API (the control
// plane provider, the MachineDeployment), or else the deprecated
// spec.failureDomain of the XOMachine. Empty when the machine has none.
func MachineFailureDomain(xoMachine *infrastructurev1beta2.XOMachine, machine *clusterv1.Machine) string {
	if machine != nil && machine.Spec.FailureDomain != "" {
		return machine.Spec.FailureDomain
	}
	if xoMachine.Spec.FailureDomain != nil {
		return *xoMachine.Spec.FailureDomain
	}
	return ""
}

// FindFailureDomain returns the failure domain named name of the XOCluster
// spec.failureDomains, or nil.
func FindFailureDomain(xoCluster *infrastructurev1beta2.XOCluster, name string) *infrastructurev1beta2.XOFailureDomain {
	if xoCluster == nil {
		return nil
	}
	for i := range xoCluster.Spec.FailureDomains {
		if xoCluster.Spec.FailureDomains[i].Name == name {
			return &xoCluster.Spec.FailureDomains[i]
		}
	}
	return nil
}

// FailureDomainHost returns the host of the failure domain the machine is
// placed in (MachineFailureDomain), looked up in the spec.failureDomains of
// the XOCluster of its cluster. It is nil when the machine has no failure
// domain, or when the XOCluster declares none: the domain is then ignored, as
// before failure domains were supported (a failureDomain set by hand on a
// MachineDeployment or an XOMachine). A domain missing from the declared ones,
// or a host that cannot be resolved, is an error: the VM is not created rather
// than placed anywhere.
func FailureDomainHost(ctx context.Context, c client.Client, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, machine *clusterv1.Machine, poolID uuid.UUID) (*uuid.UUID, error) {
	domain := MachineFailureDomain(xoMachine, machine)
	if domain == "" {
		return nil, nil
	}

	clusterName := xoMachine.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" && machine != nil {
		clusterName = machine.Spec.ClusterName
	}
	if clusterName == "" {
		return nil, fmt.Errorf("failure domain %q: the machine has no cluster to read its failure domains from", domain)
	}
	xoCluster, err := GetXOCluster(ctx, c, xoMachine.Namespace, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failure domain %q: failed to read the XOCluster: %w", domain, err)
	}
	if xoCluster == nil || len(xoCluster.Spec.FailureDomains) == 0 {
		return nil, nil
	}
	failureDomain := FindFailureDomain(xoCluster, domain)
	if failureDomain == nil {
		return nil, fmt.Errorf("failure domain %q is not in the spec.failureDomains of the XOCluster", domain)
	}

	hostID, err := ResolveHostID(ctx, xoClient, failureDomain.HostID, failureDomain.HostName, poolID)
	if err != nil {
		return nil, fmt.Errorf("failure domain %q: %w", domain, err)
	}
	return &hostID, nil
}

// ResolveHostID resolves a host UUID from either a direct UUID string or a
// name label lookup. The name must match exactly one host of the pool (the
// pool of the machine): Xen Orchestra does not enforce unique names.
func ResolveHostID(ctx context.Context, xoClient *xok8scommon.XoClient, hostIDStr string, hostName string, poolID uuid.UUID) (uuid.UUID, error) {
	if hostIDStr != "" {
		u, err := uuid.FromString(hostIDStr)
		if err != nil {
			return uuid.Nil, fmt.Errorf("invalid host ID %q: %w", hostIDStr, err)
		}
		return u, nil
	}
	if hostName == "" {
		return uuid.Nil, fmt.Errorf("host must specify either hostID or hostName")
	}

	hosts, err := xoClient.Client.Host().GetAll(ctx, 0, nameLabelFilter(hostName))
	if err != nil {
		return uuid.Nil, fmt.Errorf("host lookup: %w", err)
	}
	// the filter is a search: only an exact name, in the pool, matches
	var found []uuid.UUID
	for _, host := range hosts {
		if host == nil || host.NameLabel != hostName {
			continue
		}
		if poolID != uuid.Nil && host.PoolID != poolID && host.Pool != poolID {
			continue
		}
		found = append(found, host.ID)
	}
	switch len(found) {
	case 0:
		return uuid.Nil, fmt.Errorf("host %q not found in the pool", hostName)
	case 1:
		return found[0], nil
	default:
		return uuid.Nil, fmt.Errorf("%d hosts of the pool are named %q: set hostID", len(found), hostName)
	}
}
