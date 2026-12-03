package xomachine

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	xoclient "github.com/vatesfr/xenorchestra-go-sdk/client"
	"github.com/vatesfr/xenorchestra-go-sdk/pkg/payloads"
	xok8scommon "github.com/vatesfr/xenorchestra-k8s-common"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

// DuplicateNameFunc is called by CreateVM when other VMs, not created for this
// machine, already carry the name of the VM it is about to create. count is how
// many such VMs were found.
type DuplicateNameFunc func(vmName string, count int)

// CreateVM creates the machine's VM, or adopts the one an interrupted create
// left behind. Xen Orchestra does not enforce unique names: when other VMs
// already carry vmName, the VM is created anyway and onDuplicateName, when not
// nil, is called so the caller can warn about it.
func CreateVM(ctx context.Context, c client.Client, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, poolID uuid.UUID, templateID uuid.UUID, cloudConfig string, networkConfig *string, vmName string, providerName string, onDuplicateName DuplicateNameFunc) (*payloads.VM, error) {
	logger := log.FromContext(ctx)

	// The unique marker this provider writes into the VM at creation. It is
	// what a retry uses to recognize a VM a failed create left behind: a name
	// label is NOT unique in Xen Orchestra and can only narrow a search.
	marker := vmMarker(xoMachine)
	createParams := buildCreateParams(templateID, vmName, cloudConfig, networkConfig, marker)

	if xoMachine.Spec.ResourceSet != nil && xoMachine.Spec.ResourceSet.Memory != "" {
		memQty, err := resource.ParseQuantity(xoMachine.Spec.ResourceSet.Memory)
		if err != nil {
			logger.Error(err, "Failed to parse memory quantity", "memory", xoMachine.Spec.ResourceSet.Memory)
			return nil, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "InvalidMemoryQuantity")
		}
		memBytes := int(memQty.Value())
		createParams.Memory = &memBytes
		logger.Info("Set VM memory", "memory", xoMachine.Spec.ResourceSet.Memory, "bytes", memBytes)
	}

	v1Client := xoClient.Client.V1Client()
	v1Concrete, v1Ok := v1Client.(*xoclient.Client)

	addVIFsToParams(ctx, xoMachine, v1Client, createParams, poolID)

	// Idempotency first. A previous reconcile may have created this VM and then
	// lost the result: the API can create the VM and still answer with an error
	// (the bare-task/unmarshal quirk handled below), or the providerID write can
	// fail after the VM exists. Either way the XOMachine has no providerID, the
	// next reconcile calls CreateVM again, and -- without this lookup -- a SECOND
	// VM is created. The first is left untagged and Halted, unreferenced: the
	// orphan this provider used to leak (see CAVP/NEXT.md). Adopting a VM with
	// the same name, not owned by another machine, is what closes that.
	vm, foreign := findAdoptableVM(ctx, xoClient, vmName, marker)
	if vm == nil && foreign > 0 && onDuplicateName != nil {
		onDuplicateName(vmName, foreign)
	}
	if vm != nil {
		logger.Info("adopting an existing VM with the same name instead of creating a second",
			"name", vmName, "id", vm.ID.String())
	} else {
		var err error
		vm, err = xoClient.Client.VM().Create(ctx, poolID, createParams)
		if err != nil {
			if strings.Contains(err.Error(), "unmarshal") {
				logger.Info("V2 API created VM but returned bare task ID, extracting", "error", err)
				vm, err = handleV2BareTaskResponse(ctx, xoClient, err)
			}
			if err != nil {
				// The create may still have succeeded server-side. Look once
				// more before giving up, so the retry adopts rather than
				// duplicating.
				if vm, _ = findAdoptableVM(ctx, xoClient, vmName, marker); vm != nil {
					logger.Info("adopted the VM a failed create left behind",
						"name", vmName, "id", vm.ID.String())
				} else {
					logger.Error(err, "Failed to create VM", "name", vmName)
					return nil, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmCreationFailed")
				}
			}
		}
	}

	logger.Info("VM created", "name", vm.NameLabel, "id", vm.ID.String(), "pool", poolID.String())

	resizeDiskIfNeeded(ctx, xoMachine, vm, v1Client, v1Concrete, v1Ok)
	setCPUsIfNeeded(ctx, xoMachine, vm, v1Concrete, v1Ok)
	setBootOrder(ctx, vm, v1Concrete, v1Ok)

	providerID := xok8scommon.GetProviderID(poolID, vm)
	if err := saveProviderID(ctx, c, xoMachine, providerID); err != nil {
		return nil, err
	}
	logger.Info("ProviderID saved", "providerID", providerID)

	SetVMTags(ctx, c, xoMachine, vm.ID, xoClient, providerName)

	return vm, nil
}

// SetVMTags applies identifying tags to the VM so it can be recognized in XO
// (owning provider, cluster name, CAPI machine name, role, bootstrap provider),
// followed by the additional tags declared in the XOCluster and XOMachine
// spec.tags. Best-effort: errors are logged and the reconcile continues.
// Idempotent, safe to call on every reconcile.
func SetVMTags(ctx context.Context, c client.Client, xoMachine *infrastructurev1beta2.XOMachine, vmID uuid.UUID, xoClient *xok8scommon.XoClient, providerName string) {
	logger := log.FromContext(ctx)
	if xoClient == nil {
		return
	}
	v1Client := xoClient.Client.V1Client()
	v1Concrete, v1Ok := v1Client.(*xoclient.Client)
	if !v1Ok || v1Concrete == nil {
		return
	}

	tags := vmTags(xoMachine, providerName, clusterTags(ctx, c, xoMachine))
	for _, tag := range tags {
		if err := v1Concrete.AddTag(vmID.String(), tag); err != nil {
			logger.Info("Failed to set VM tag (will continue)", "id", vmID.String(), "tag", tag, "error", err)
			return
		}
	}
	logger.Info("Set VM tags", "id", vmID.String(), "tags", tags)
}

// clusterTags returns the spec.tags of the XOCluster the machine belongs to.
// Best-effort: when the XOCluster cannot be found, no cluster tag is applied
// and the next reconcile retries.
func clusterTags(ctx context.Context, c client.Client, xoMachine *infrastructurev1beta2.XOMachine) []string {
	clusterName := xoMachine.Labels[clusterv1.ClusterNameLabel]
	if c == nil || clusterName == "" {
		return nil
	}
	xoCluster, err := GetXOCluster(ctx, c, xoMachine.Namespace, clusterName)
	if err != nil {
		log.FromContext(ctx).Info("Failed to get XOCluster for VM tags (will continue)", "cluster", clusterName, "error", err)
		return nil
	}
	if xoCluster == nil {
		return nil
	}
	return xoCluster.Spec.Tags
}

// vmTags builds the tags for a VM. It is always tagged with "vates-capi"
// (managed by this provider); the "bootstrap:<name>" tag is added only when
// the XOMachine declares a bootstrap provider name. The name is purely
// informational: it never drives behavior. The user-defined cluster tags,
// then machine spec.tags, are appended, skipping duplicates.
func vmTags(xoMachine *infrastructurev1beta2.XOMachine, providerName string, clusterTags []string) []string {
	role := "worker"
	if _, ok := xoMachine.Labels[clusterv1.MachineControlPlaneLabel]; ok {
		role = "control-plane"
	}
	tags := []string{
		"vates-capi",
		"cluster-name:" + xoMachine.Labels[clusterv1.ClusterNameLabel],
		"machine:" + xoMachine.Name,
		"role:" + role,
	}
	if providerName != "" {
		tags = append(tags, "bootstrap:"+providerName)
	}
	for _, tag := range slices.Concat(clusterTags, xoMachine.Spec.Tags) {
		if tag != "" && !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	return tags
}

func buildCreateParams(templateID uuid.UUID, vmName string, cloudConfig string, networkConfig *string, marker string) *payloads.CreateVMParams {
	createParams := &payloads.CreateVMParams{
		NameLabel: vmName,
		// The marker is set HERE, in the same call that creates the VM, so it
		// is present even if the create's result is lost. Tags cannot do this:
		// the API sets them in a second call, which is exactly the window in
		// which the orphan leak happened. See vmMarker.
		NameDescription: marker,
		Template:        templateID,
		AutoPoweron:     ptr.To(false),
		Clone:           ptr.To(true),
		CloudConfig:     ptr.To(cloudConfig),
		NetworkConfig:   networkConfig,
	}
	return createParams
}

func addVIFsToParams(ctx context.Context, xoMachine *infrastructurev1beta2.XOMachine, v1Client xoclient.XOClient, createParams *payloads.CreateVMParams, poolID uuid.UUID) {
	logger := log.FromContext(ctx)
	if xoMachine.Spec.NetworkConfig == nil || len(xoMachine.Spec.NetworkConfig.Networks) == 0 {
		return
	}
	for i, netConfig := range xoMachine.Spec.NetworkConfig.Networks {
		networkID, err := ResolveNetworkID(v1Client, netConfig, poolID)
		if err != nil {
			logger.Error(err, "Failed to resolve network for VM creation", "network", netConfig.Name)
			continue
		}
		device := fmt.Sprintf("%d", i)
		createParams.VIFs = append(createParams.VIFs, payloads.VIFParams{
			Device:  &device,
			Network: &networkID,
		})
		logger.Info("Adding VIF to VM creation params", "network", networkID, "device", device)
	}
}

func resizeDiskIfNeeded(ctx context.Context, xoMachine *infrastructurev1beta2.XOMachine, vm *payloads.VM, v1Client xoclient.XOClient, v1Concrete *xoclient.Client, v1Ok bool) {
	logger := log.FromContext(ctx)
	diskSize := ""
	if xoMachine.Spec.ResourceSet != nil {
		diskSize = xoMachine.Spec.ResourceSet.DiskSize
	}
	if diskSize == "" || !v1Ok {
		return
	}
	diskQty, qErr := resource.ParseQuantity(diskSize)
	if qErr != nil {
		return
	}
	disks, dErr := v1Client.GetDisks(&xoclient.Vm{Id: vm.ID.String()})
	if dErr != nil {
		logger.Error(dErr, "Failed to get disks for VM resize")
		return
	}
	mainDisk := findMainDisk(disks)
	if mainDisk == nil {
		logger.Info("No main disk found for VM resize", "diskCount", len(disks))
		return
	}
	requestedSize := diskQty.Value()
	if int64(mainDisk.Size) >= requestedSize {
		logger.Info("VM disk already at or above requested size, skipping resize", "currentSize", mainDisk.Size, "requestedSize", requestedSize, "diskSize", diskSize, "vdi", mainDisk.VDIId)
		return
	}
	var success bool
	if err := v1Concrete.Call("vdi.set", map[string]any{
		"id":   mainDisk.VDIId,
		"size": requestedSize,
	}, &success); err != nil {
		logger.Info("Failed to set disk size (will continue)", "diskSize", diskSize, "requestedSize", requestedSize, "currentSize", mainDisk.Size, "vdi", mainDisk.VDIId, "error", err)
		return
	}
	logger.Info("Set VM disk size", "diskSize", diskSize, "vdi", mainDisk.VDIId, "name", mainDisk.NameLabel, "success", success)
}

// findMainDisk selects the OS disk of a VM among the disks returned by the
// XO API. The API returns disks in non-deterministic order, so the first
// element cannot be trusted. The OS disk is identified by the bootable VBD;
// when none is bootable, the disk with the lowest position is used, ignoring
// the cloud-init config drive. A single-disk VM is always treated as having
// its only disk as the main disk.
func findMainDisk(disks []xoclient.Disk) *xoclient.Disk {
	if len(disks) == 0 {
		return nil
	}
	if len(disks) == 1 {
		return &disks[0]
	}
	for i := range disks {
		if disks[i].IsCdDrive || isCloudConfigDrive(disks[i]) {
			continue
		}
		if disks[i].Bootable {
			return &disks[i]
		}
	}
	var best *xoclient.Disk
	for i := range disks {
		if disks[i].IsCdDrive || isCloudConfigDrive(disks[i]) {
			continue
		}
		if best == nil || diskOrder(disks[i], *best) < 0 {
			disk := disks[i]
			best = &disk
		}
	}
	return best
}

// isCloudConfigDrive reports whether the disk is the cloud-init config drive,
// identified by its name label. The match is specific to config drives (e.g.
// XO's "XO CloudConfigDrive") so that Talos disks named "*-nocloud" are not
// mistaken for config drives, and OS disks whose name merely mentions
// cloud-init (e.g. "Ubuntu 24.04 Cloud-Init (Hub)") are not skipped.
func isCloudConfigDrive(d xoclient.Disk) bool {
	name := strings.ToLower(d.NameLabel)
	return strings.Contains(name, "cloudconfigdrive") ||
		strings.Contains(name, "cloud config drive")
}

// diskOrder returns a negative number when a is ordered before b, zero when
// they are equivalent, and a positive number otherwise. Disks are ordered by
// their position first, then by their device name.
func diskOrder(a, b xoclient.Disk) int {
	pa, aOk := parseDiskPosition(a.Position)
	pb, bOk := parseDiskPosition(b.Position)
	switch {
	case aOk && bOk:
		if pa != pb {
			return pa - pb
		}
	case aOk != bOk:
		if aOk {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Device, b.Device)
}

// parseDiskPosition parses a VBD position string (e.g. "0", "1") into an int.
func parseDiskPosition(position string) (int, bool) {
	if position == "" {
		return 0, false
	}
	n, err := strconv.Atoi(position)
	if err != nil {
		return 0, false
	}
	return n, true
}

// persistentVolumeTagPrefix is the VDI tag prefix the Xen Orchestra CSI driver
// uses to mark the volumes it manages. It is the only reliable marker: the VDI
// name label prefix is configurable per cluster (it defaults to "csi-" but can
// be changed), while the tag is always set.
const persistentVolumeTagPrefix = "k8s:volumeId:"

// DetachPersistentVolumes removes the VBDs attaching CSI-managed persistent
// volume VDIs to the VM, before the VM is deleted, so that deleting the VM
// cannot take the PV data down with it (xo-server's vm.delete removes the
// VM's disks). The VDI itself is never deleted: removing a VBD only detaches
// it from the VM. The OS disk, config drive and CD-ROMs are left untouched:
// they are removed together with the VM.
//
// It uses two v2 REST calls and no v1 call:
//   - the VM-scoped VDI sub-resource, filtered on the CSI tag, returns the
//     persistent volume VDIs of this VM. The tag alone cannot be combined with
//     the VM in a single filter on the VBD list: the xo object model flattens
//     relations to bare UUIDs (a VBD carries only the VDI's UUID), so a VBD
//     cannot be filtered on its VDI's tags;
//   - the VBDs of the VM are then listed and matched against those VDIs in
//     memory.
//
// The VBD itself must be removed (DELETE /vbds/:id), which detaches the VDI
// from the VM without deleting it. XO unplugs the disk as part of the delete,
// so no explicit disconnect is needed; this also works for halted VMs, whose
// disks are not attached but still reference their VDI.
//
// It is best-effort: a VM or VBD already gone (HTTP 404) is not an error, so
// the call is safe to repeat.
func DetachPersistentVolumes(ctx context.Context, xoClient *xok8scommon.XoClient, vmID uuid.UUID) error {
	logger := log.FromContext(ctx)

	vdis, err := xoClient.Client.VM().GetVDIs(ctx, vmID, 0, "tags:/^"+persistentVolumeTagPrefix+"/")
	if err != nil {
		if IsNotFoundError(err) {
			logger.Info("VM not found, no persistent volume to detach", "id", vmID.String())
			return nil
		}
		return fmt.Errorf("failed to list persistent volume VDIs for VM %s: %w", vmID, err)
	}
	if len(vdis) == 0 {
		return nil
	}

	pvVDIs := make(map[uuid.UUID]struct{}, len(vdis))
	for _, vdi := range vdis {
		pvVDIs[vdi.ID] = struct{}{}
	}

	vbds, err := xoClient.Client.VBD().GetAll(ctx, 0, "VM:"+vmID.String())
	if err != nil {
		if IsNotFoundError(err) {
			logger.Info("VM not found, no persistent volume VBD to detach", "id", vmID.String())
			return nil
		}
		return fmt.Errorf("failed to list VBDs for VM %s: %w", vmID, err)
	}

	for _, vbd := range vbds {
		if vbd.VDI == nil {
			continue
		}
		if _, ok := pvVDIs[*vbd.VDI]; !ok {
			continue
		}

		vbdID := vbd.ID.String()
		vdiID := vbd.VDI.String()

		// Remove the VBD itself (detaches the VDI from the VM without deleting
		// it). XO unplugs the disk as part of the delete, so no explicit
		// disconnect is needed.
		if err := xoClient.Client.VBD().Delete(ctx, vbd.ID); err != nil {
			if IsNotFoundError(err) {
				logger.Info("Persistent volume VBD already removed", "id", vmID.String(), "vbd", vbdID, "vdi", vdiID)
				continue
			}
			logger.Error(err, "Failed to remove persistent volume VBD", "id", vmID.String(), "vbd", vbdID, "vdi", vdiID)
			return err
		}
		logger.Info("Detached persistent volume VBD", "id", vmID.String(), "vbd", vbdID, "vdi", vdiID)
	}

	return nil
}

// HardShutdownVM force-stops the VM and waits for the resulting XO task. It
// tolerates the SDK's bare-task unmarshal quirk (the task is still issued) but
// reports an error when the shutdown could not be confirmed, so callers that
// must rely on the VM being stopped can requeue.
func HardShutdownVM(ctx context.Context, xoClient *xok8scommon.XoClient, vmID uuid.UUID) error {
	logger := log.FromContext(ctx)

	taskID, err := xoClient.Client.VM().HardShutdown(ctx, vmID)
	if err != nil {
		if strings.Contains(err.Error(), "unmarshal") {
			taskPath, extractErr := ExtractBareTaskPath(err)
			if extractErr != nil || taskPath == "" {
				return fmt.Errorf("extracting bare hard shutdown task for VM %s: %w", vmID, err)
			}
			logger.Info("HardShutdown issued via bare task, waiting", "id", vmID.String(), "task", taskPath)
			if _, waitErr := xoClient.Client.Task().Wait(ctx, taskPath); waitErr != nil {
				return fmt.Errorf("waiting for hard shutdown task %s: %w", taskPath, waitErr)
			}
			return nil
		}
		return fmt.Errorf("hard shutting down VM %s: %w", vmID, err)
	}

	task, waitErr := xoClient.Client.Task().Wait(ctx, taskID)
	if waitErr != nil {
		return fmt.Errorf("waiting for hard shutdown task %s: %w", taskID, waitErr)
	}
	if task.Status != payloads.Success {
		return fmt.Errorf("hard shutdown task %s not successful: %s", taskID, task.Status)
	}
	return nil
}

// StopVMIfNotDetachable stops a VM whose power state prevents XCP-ng from
// unplugging its disks. A Paused or Suspended VM cannot release a VBD
// (XCP-ng answers OPERATION_NOT_ALLOWED), so DetachPersistentVolumes would
// retry forever and the XOMachine finalizer would never be released. The guest
// is not executing in those states, so a hard shutdown cannot lose in-flight
// writes and makes the disks detachable.
//
// It is a no-op for Running and Halted VMs: a running VM must be detached
// (unplugged) before being stopped, and a halted VM is already detachable.
func StopVMIfNotDetachable(ctx context.Context, xoClient *xok8scommon.XoClient, vmID uuid.UUID) error {
	logger := log.FromContext(ctx)

	vm, err := xoClient.Client.VM().GetByID(ctx, vmID)
	if err != nil {
		if IsNotFoundError(err) {
			logger.Info("VM not found, nothing to stop", "id", vmID.String())
			return nil
		}
		return fmt.Errorf("failed to get VM %s power state: %w", vmID, err)
	}
	if vm == nil {
		return nil
	}

	if vm.PowerState != payloads.PowerStatePaused && vm.PowerState != payloads.PowerStateSuspended {
		return nil
	}

	logger.Info("VM is not in a detachable power state, stopping it before detaching persistent volumes",
		"id", vmID.String(), "powerState", vm.PowerState)
	return HardShutdownVM(ctx, xoClient, vmID)
}

func setCPUsIfNeeded(ctx context.Context, xoMachine *infrastructurev1beta2.XOMachine, vm *payloads.VM, v1Concrete *xoclient.Client, v1Ok bool) {
	logger := log.FromContext(ctx)
	if xoMachine.Spec.ResourceSet == nil || xoMachine.Spec.ResourceSet.CPUs == nil || !v1Ok {
		return
	}
	cpus := int(*xoMachine.Spec.ResourceSet.CPUs)
	var success bool
	if err := v1Concrete.Call("vm.set", map[string]any{
		"id":   vm.ID.String(),
		"CPUs": cpus,
	}, &success); err != nil {
		logger.Error(err, "Failed to set CPUs after VM creation", "cpus", cpus)
		return
	}
	logger.Info("Set VM CPUs", "cpus", cpus)
}

func setBootOrder(ctx context.Context, vm *payloads.VM, v1Concrete *xoclient.Client, v1Ok bool) {
	logger := log.FromContext(ctx)
	if !v1Ok {
		logger.Info("V1 client not available or type assertion failed, skipping boot order configuration")
		return
	}
	var success bool
	if err := v1Concrete.Call("vm.setBootOrder", map[string]any{
		"vm":    vm.ID.String(),
		"order": "cd",
	}, &success); err != nil {
		logger.Error(err, "Failed to set boot order to disk", "id", vm.ID.String())
		return
	}
	logger.Info("Set VM boot order to disk", "id", vm.ID.String(), "success", success)
}

// keepsProviderID returns an error when the XOMachine already has another
// spec.providerID than providerID.
func keepsProviderID(xoMachine *infrastructurev1beta2.XOMachine, providerID string) error {
	if existing := xoMachine.Spec.ProviderID; existing != nil && *existing != "" && *existing != providerID {
		return fmt.Errorf("refusing to replace spec.providerID %q with %q: the machine already has a VM", *existing, providerID)
	}
	return nil
}

// saveProviderID records the providerID of the VM just created, in spec and
// status. It never replaces another spec.providerID: that one names the VM the
// machine already has (spec survives a clusterctl move, status does not), and
// Cluster API copies it into the Machine and matches the Node with it.
// Replacing it would silently point the machine at a second VM.
func saveProviderID(ctx context.Context, c client.Client, xoMachine *infrastructurev1beta2.XOMachine, providerID string) error {
	logger := log.FromContext(ctx)
	if err := keepsProviderID(xoMachine, providerID); err != nil {
		logger.Error(err, "Failed to save providerID")
		return err
	}
	xoMachine.Spec.ProviderID = &providerID
	if err := c.Update(ctx, xoMachine); err != nil {
		if !apierrors.IsConflict(err) {
			logger.Error(err, "Failed to save providerID in spec after VM creation")
			return err
		}
		logger.Info("Conflict saving providerID in spec, retrying")
		if err := c.Get(ctx, types.NamespacedName{Namespace: xoMachine.Namespace, Name: xoMachine.Name}, xoMachine); err != nil {
			return err
		}
		if err := keepsProviderID(xoMachine, providerID); err != nil {
			logger.Error(err, "Failed to save providerID after retry")
			return err
		}
		xoMachine.Spec.ProviderID = &providerID
		if err := c.Update(ctx, xoMachine); err != nil {
			logger.Error(err, "Failed to save providerID in spec after retry")
			return err
		}
	}
	xoMachine.Status.ProviderID = &providerID
	if err := c.Status().Update(ctx, xoMachine); err != nil {
		if !apierrors.IsConflict(err) {
			logger.Error(err, "Failed to save providerID in status after VM creation")
			return err
		}
		logger.Info("Conflict saving providerID in status, retrying")
		if err := c.Get(ctx, types.NamespacedName{Namespace: xoMachine.Namespace, Name: xoMachine.Name}, xoMachine); err != nil {
			return err
		}
		xoMachine.Status.ProviderID = &providerID
		if err := c.Status().Update(ctx, xoMachine); err != nil {
			logger.Error(err, "Failed to save providerID in status after retry")
			return err
		}
	}
	return nil
}

// vmMarker is the unique, stable string this provider writes into a VM's
// description at creation, so a create whose result is lost can be recognized
// and adopted on the retry. It is derived from the XOMachine UID: unique across
// management clusters and never reused.
//
// A name label cannot serve this purpose: Xen Orchestra does not enforce
// uniqueness on name_label, so two VMs -- another machine's, another cluster's,
// a user's -- can share one. The name only narrows the search; the marker is
// what proves the VM is ours. An empty marker (no UID, as in some unit tests)
// disables adoption on purpose: without a unique handle, creating is the safe
// choice.
func vmMarker(xoMachine *infrastructurev1beta2.XOMachine) string {
	if xoMachine == nil || xoMachine.UID == "" {
		return ""
	}
	return "vates-capi-machine:" + string(xoMachine.UID)
}

// findAdoptableVM looks for the VM this XOMachine created, that a previous,
// interrupted create left behind, so the reconcile adopts it instead of
// creating a second one. It is best-effort: a lookup that fails returns nil and
// creation proceeds -- the old behavior is better than a node that never comes
// up.
//
// The name label filters the list down (the VM was created with this name); the
// marker, matched exactly, is what decides. The same lookup also returns how
// many other VMs already carry the name, so a duplicate name costs no extra
// call.
func findAdoptableVM(ctx context.Context, xoClient *xok8scommon.XoClient, vmName, marker string) (*payloads.VM, int) {
	if marker == "" {
		return nil, 0
	}
	logger := log.FromContext(ctx)
	vms, err := xoClient.Client.VM().GetAll(ctx, 0, nameLabelFilter(vmName))
	if err != nil {
		logger.Info("could not list VMs while looking for an adoptable one; creating a new VM",
			"name", vmName, "error", err)
		return nil, 0
	}
	return adoptableVM(vms, vmName, marker), foreignVMCount(vms, vmName, marker)
}

// adoptableVM returns the VM carrying this provider's marker, or nil. A name
// match alone is NEVER enough: name_label is not unique in Xen Orchestra, so a
// VM with the same name that does not carry the marker is not ours and is left
// untouched.
func adoptableVM(vms []*payloads.VM, vmName, marker string) *payloads.VM {
	if marker == "" {
		return nil
	}
	for _, vm := range vms {
		if vm == nil || vm.NameDescription != marker {
			continue
		}
		if vmName != "" && vm.NameLabel != vmName {
			continue
		}
		return vm
	}
	return nil
}

// LookupExistingVM looks up an already-known VM by its ID.
func LookupExistingVM(ctx context.Context, c client.Client, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, vmID uuid.UUID) (*payloads.VM, error) {
	logger := log.FromContext(ctx)

	vm, err := xoClient.Client.VM().GetByID(ctx, vmID)
	if err != nil {
		logger.Error(err, "Failed to get existing VM by providerID", "vmID", vmID.String())
		return nil, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmNotFound")
	}
	logger.Info("Found existing VM from providerID", "id", vm.ID.String(), "name", vm.NameLabel)
	return vm, nil
}

// StartVM starts the VM if it is not already running. It waits for the start
// task to complete and returns the updated VM, a boolean indicating whether
// the VM was started by this call, and any error.
func StartVM(ctx context.Context, c client.Client, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, vm *payloads.VM) (*payloads.VM, bool, error) {
	logger := log.FromContext(ctx)
	vmWasStarted := false

	if vm.PowerState != payloads.PowerStateRunning {
		taskID, err := xoClient.Client.VM().Start(ctx, vm.ID, nil)
		if err != nil {
			if isUnmarshalError(err) {
				logger.Info("VM start issued (unmarshal from old API), checking state", "id", vm.ID.String())
				if freshVM, checkErr := xoClient.Client.VM().GetByID(ctx, vm.ID); checkErr == nil {
					vm = freshVM
				}
				if vm.PowerState == payloads.PowerStateRunning {
					vmWasStarted = true
				}
			} else {
				logger.Error(err, "Failed to start VM", "id", vm.ID.String())
				return nil, false, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmStartFailed")
			}
		} else {
			logger.Info("Waiting for VM start task", "task", taskID)

			task, err := xoClient.Client.Task().Wait(ctx, taskID)
			if err != nil {
				logger.Error(err, "Failed to wait for VM start", "task", taskID)
				return nil, false, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmStartFailed")
			}
			if task.Status != payloads.Success {
				err := fmt.Errorf("VM start task %s status: %s", taskID, task.Status)
				logger.Info("VM start task did not succeed", "task", taskID, "status", task.Status)
				return nil, false, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmStartFailed")
			}

			vmWasStarted = true
			logger.Info("VM started", "name", vm.NameLabel, "id", vm.ID.String())
		}
	} else {
		logger.Info("VM already running, skipping start", "id", vm.ID.String())
	}

	vm, err := xoClient.Client.VM().GetByID(ctx, vm.ID)
	if err != nil {
		logger.Error(err, "Failed to re-fetch VM after start", "id", vm.ID.String())
		return nil, false, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VmRefetchFailed")
	}

	return vm, vmWasStarted, nil
}

// ResolveVMIP returns the IPv4 address of the VM, falling back from the V2
// MainIpAddress (which can be an IPv6 link-local) to the V1 Addresses field.
// When both are empty, it retries with exponential backoff capped at 2 minutes.
func ResolveVMIP(ctx context.Context, xoClient *xok8scommon.XoClient, vm *payloads.VM) string {
	logger := log.FromContext(ctx)

	vmIP := vm.MainIpAddress
	if nodeIPv4(vmIP) {
		return vmIP
	}

	v1Client := xoClient.Client.V1Client()
	if v1Client == nil {
		logger.Info("V1 client not available, cannot resolve IP via V1 API", "id", vm.ID.String())
		return vmIP
	}

	deadline := time.NewTimer(2 * time.Minute)
	defer deadline.Stop()
	backoff := 1 * time.Second

	for {
		v1VM, err := v1Client.GetVm(xoclient.Vm{Id: vm.ID.String()})
		if err != nil {
			logger.Error(err, "Failed to get VM from V1 API, retrying", "id", vm.ID.String())
		} else if v1VM != nil {
			for _, addr := range v1VM.Addresses {
				if nodeIPv4(addr) {
					logger.Info("Resolved VM IP from V1 Addresses", "id", vm.ID.String(), "ip", addr)
					return addr
				}
			}
			logger.Info("VM IP not yet available, retrying", "id", vm.ID.String(), "mainIp", vm.MainIpAddress, "v1Addresses", v1VM.Addresses)
		} else {
			logger.Info("V1 API returned nil VM, retrying", "id", vm.ID.String())
		}

		select {
		case <-ctx.Done():
			logger.Info("Context cancelled while resolving VM IP", "id", vm.ID.String())
			return ""
		case <-deadline.C:
			logger.Info("Timeout resolving VM IP after 2m", "id", vm.ID.String())
			return ""
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 8*time.Second)
	}
}

// nodeIPv4 reports whether addr is usable as a Kubernetes node address.
//
// Both link-local families are rejected. IPv4 link-local (169.254/16) is what
// the DHCP client assigns while it waits for a lease, and IPv6 link-local
// (fe80::/10) is what the guest tools report first; a node advertising either is
// unreachable from the API server, and the mistake surfaces much later as a join
// that never completes. Only dotted-quad addresses are accepted: the node, its
// peers and the control plane endpoint are all IPv4 in this design.
func nodeIPv4(addr string) bool {
	return addr != "" &&
		!strings.HasPrefix(addr, "fe80:") &&
		!strings.HasPrefix(addr, "169.254.") &&
		strings.Contains(addr, ".")
}

// ResolveVMIPNow returns the VM's IPv4 address from what Xen Orchestra reports
// right now, without waiting.
//
// It is the single-attempt form of ResolveVMIP, for callers that must not block
// for two minutes. A machine that is already Ready is refreshed on every
// reconcile, and a reboot in progress leaves the address empty for a while; an
// empty return therefore means "not known yet", never "no address".
func ResolveVMIPNow(xoClient *xok8scommon.XoClient, vm *payloads.VM) string {
	if nodeIPv4(vm.MainIpAddress) {
		return vm.MainIpAddress
	}
	v1Client := xoClient.Client.V1Client()
	if v1Client == nil {
		return ""
	}
	v1VM, err := v1Client.GetVm(xoclient.Vm{Id: vm.ID.String()})
	if err != nil || v1VM == nil {
		return ""
	}
	for _, addr := range v1VM.Addresses {
		if nodeIPv4(addr) {
			return addr
		}
	}
	return ""
}

// SetNodeAddress records addr as the machine's InternalIP, reporting whether it
// changed anything.
//
// The address is the one part of a machine's status Xen Orchestra can change
// behind the controller's back: the guest reports its own address, and a DHCP
// lease can move across a reboot. Every consumer of the Machine reads it from
// here -- Cluster API's association with the workload Node, and the cluster
// endpoint when no VIP is configured -- so a stale address is a wrong address
// everywhere. An empty addr is ignored: it means the address is not known yet,
// and overwriting a good one with nothing would turn a stale address into a
// missing one.
func SetNodeAddress(xoMachine *infrastructurev1beta2.XOMachine, addr string) bool {
	if addr == "" {
		return false
	}
	for i, a := range xoMachine.Status.Addresses {
		if a.Type != corev1.NodeInternalIP {
			continue
		}
		if a.Address == addr {
			return false
		}
		xoMachine.Status.Addresses[i].Address = addr
		return true
	}
	xoMachine.Status.Addresses = append(xoMachine.Status.Addresses, corev1.NodeAddress{
		Type:    corev1.NodeInternalIP,
		Address: addr,
	})
	return true
}

// ManageVIFs ensures all desired VIFs are connected and sets the allowed IP
// range if configured.
func ManageVIFs(ctx context.Context, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, vm *payloads.VM) error {
	if xoMachine.Spec.NetworkConfig == nil || len(xoMachine.Spec.NetworkConfig.Networks) == 0 {
		return nil
	}

	logger := log.FromContext(ctx)
	v1Client := xoClient.Client.V1Client()
	if v1Client == nil {
		return fmt.Errorf("v1 client not available (V1Client returned nil)")
	}
	v1VM := &xoclient.Vm{Id: vm.ID.String()}

	logger.Info("Checking existing VIFs")

	existingVIFs, err := v1Client.GetVIFs(v1VM)
	if err != nil {
		return fmt.Errorf("failed to get existing VIFs: %w", err)
	}

	for _, vif := range existingVIFs {
		if !vif.Attached {
			logger.Info("VIF is disconnected, connecting", "vifId", vif.Id, "network", vif.Network)
			if err := v1Client.ConnectVIF(&vif); err != nil {
				logger.Error(err, "Failed to connect VIF, will retry", "vifId", vif.Id)
				return fmt.Errorf("failed to connect VIF %s: %w", vif.Id, err)
			}
			logger.Info("Connected VIF", "vifId", vif.Id)
		}
	}

	if xoMachine.Spec.NetworkConfig.AllowedIPRange != "" {
		for _, vif := range existingVIFs {
			if rawClient, ok := v1Client.(*xoclient.Client); ok {
				var success bool
				err := rawClient.Call("vif.set", map[string]any{
					"id":           vif.Id,
					"ipv4_allowed": xoMachine.Spec.NetworkConfig.AllowedIPRange,
				}, &success)
				if err != nil {
					logger.Error(err, "Failed to set allowed IP range on VIF (may not be supported by this XO version), continuing", "vifId", vif.Id)
				} else {
					logger.Info("Set allowed IP range on VIF", "vifId", vif.Id, "range", xoMachine.Spec.NetworkConfig.AllowedIPRange)
				}
			} else {
				logger.Info("Cannot set allowed IP range: raw client access not available")
			}
		}
	}

	return nil
}

// WaitForVMReady waits for a recently-created or -started VM to become ready.
// It starts the VM if needed, resolves the IP, applies a stabilization delay
// when appropriate, manages VIFs, and marks the machine as Ready.
func WaitForVMReady(ctx context.Context, c client.Client, xoClient *xok8scommon.XoClient, xoMachine *infrastructurev1beta2.XOMachine, vm *payloads.VM) (reconcile.Result, error) {
	logger := log.FromContext(ctx)

	vm, _, err := StartVM(ctx, c, xoClient, xoMachine, vm)
	if err != nil {
		return reconcile.Result{}, err
	}

	logger.Info("Re-fetched VM state after start", "id", vm.ID.String(), "powerState", vm.PowerState, "mainIp", vm.MainIpAddress)

	vmIP := ResolveVMIP(ctx, xoClient, vm)

	if vmIP == "" {
		logger.Info("VM started but IP not yet reported by guest tools, requeuing", "id", vm.ID.String())
		if ue := UpdateCondition(ctx, c, xoMachine, metav1.ConditionFalse, "WaitingForIPAddress", "VM is running, waiting for IP address from Xen guest tools"); ue != nil {
			return reconcile.Result{}, ue
		}
		return reconcile.Result{RequeueAfter: 3 * time.Second}, nil
	}

	if err := ManageVIFs(ctx, xoClient, xoMachine, vm); err != nil {
		logger.Error(err, "Failed to manage VIFs")
		return reconcile.Result{}, WithConditionUpdate(ctx, c, xoMachine, err, metav1.ConditionFalse, "VifManagementFailed")
	}

	xoMachine.Status.Addresses = []corev1.NodeAddress{
		{
			Type:    corev1.NodeInternalIP,
			Address: vmIP,
		},
	}

	xoMachine.Status.Ready = true
	xoMachine.Status.Initialization = &infrastructurev1beta2.InitializationStatus{Provisioned: true}
	if ue := UpdateCondition(ctx, c, xoMachine, metav1.ConditionTrue, "VmReady", "VM is created, running and has an IP address"); ue != nil {
		return reconcile.Result{}, ue
	}

	return reconcile.Result{}, nil
}
