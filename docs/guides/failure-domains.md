# Failure domains

By default Xen Orchestra chooses the host of each VM: the three control planes
of a cluster can end up on the same host, and losing that host loses the
quorum of etcd. Failure domains spread the machines over the hosts of the pool.

A failure domain is a Xen Orchestra host, declared in the `spec.failureDomains`
of the [`XOCluster`](../reference/crds/xocluster.md). Cluster API places the
machines in them; the provider creates and starts each VM on the host of its
domain.

## Declaring the domains

One domain per host, by UUID (`hostID`) or by name (`hostName`, unique in the
pool):

```yaml
apiVersion: vates.infrastructure.cluster.x-k8s.io/v1beta2
kind: XOCluster
metadata:
  name: my-cluster
  namespace: default
spec:
  controlPlaneEndpoint:
    host: 10.30.139.10
    port: 6443
  failureDomains:
    - name: host-1
      hostName: xcp-host-1
    - name: host-2
      hostName: xcp-host-2
    - name: host-3
      hostID: 6b2f0c5e-8d4a-4c1b-9f3e-2a7d1c0b5e94
```

The provider publishes them in `status.failureDomains`, which Cluster API
copies to the `Cluster`:

```bash
kubectl get cluster my-cluster -o jsonpath='{.status.failureDomains}'
```

`controlPlane` (default `true`) tells whether control plane machines may be
placed in a domain: set it to `false` for a host reserved to workers.

## How the machines are placed

- **Control planes**: the control plane provider places each machine in a
  domain. `KubeadmControlPlane` and `TalosControlPlane` (from v0.5.14) choose
  the domain with the fewest machines: three control planes over three domains
  get one host each.
- **Workers**: a `MachineDeployment` is placed in the domain of its
  `spec.template.spec.failureDomain`. Use one `MachineDeployment` per domain to
  spread workers.

The `Machine` carries its domain in `spec.failureDomain`; the `XOMachine`
records it in `status.failureDomain`:

```bash
kubectl get machines -o custom-columns=NAME:.metadata.name,DOMAIN:.spec.failureDomain,NODE:.status.nodeRef.name
```

## What the provider does

1. It resolves the host of the machine's domain, before creating the VM. A
   domain the `XOCluster` does not declare, or a host it cannot find in the
   pool of the machine, sets the `FailureDomainUnresolved` condition: the VM is
   not created anywhere else.
2. It creates the VM with that host as **affinity host**.
3. It **starts the VM on that host**. When the host cannot run it (halted, in
   maintenance, not enough memory), the start fails (`VmStartFailed`) and is
   retried: the VM never silently runs elsewhere.

A VM that has already run and is restarted by the controller is started
without an explicit host: Xen Orchestra prefers its affinity host, and starts
it elsewhere when it cannot.

## Requirements and limits

- **Shared storage.** A VM starts on a given host only if the storage
  repository of its disks is reachable from that host: use a shared SR for the
  template the machines are cloned from.
- **The hosts belong to the pool of the machines** (`poolID`/`poolName` of the
  `XOMachineTemplate`).
- **Nothing moves a VM back.** A migration by hand, or by the load balancer
  plugin of Xen Orchestra, can bring two control planes to the same host; the
  provider does not move them back. The machine keeps its domain in Cluster
  API.
- **Existing machines are not moved.** Declaring domains on a running cluster
  places the machines created afterwards: a rolling update (a version bump, a
  new machine template) spreads the control planes.
- **Without `spec.failureDomains`**, the `failureDomain` of a machine is
  ignored and Xen Orchestra chooses the host, as before.
