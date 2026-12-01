package xomachine

import (
	"context"

	"github.com/gofrs/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	"github.com/vatesfr/xenorchestra-go-sdk/pkg/payloads"
	xok8scommon "github.com/vatesfr/xenorchestra-k8s-common"
	k8smocks "github.com/vatesfr/xenorchestra-k8s-common/mocks"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

var _ = Describe("MachineFailureDomain", func() {
	It("returns the failure domain of the owner Machine", func() {
		xm := &infrastructurev1beta2.XOMachine{Spec: infrastructurev1beta2.XOMachineSpec{FailureDomain: ptr.To("old")}}
		m := &clusterv1.Machine{Spec: clusterv1.MachineSpec{FailureDomain: "host-a"}}
		Expect(MachineFailureDomain(xm, m)).To(Equal("host-a"))
	})

	It("falls back to the deprecated spec.failureDomain of the XOMachine", func() {
		xm := &infrastructurev1beta2.XOMachine{Spec: infrastructurev1beta2.XOMachineSpec{FailureDomain: ptr.To("host-b")}}
		Expect(MachineFailureDomain(xm, &clusterv1.Machine{})).To(Equal("host-b"))
		Expect(MachineFailureDomain(xm, nil)).To(Equal("host-b"))
	})

	It("is empty when the machine has no failure domain", func() {
		Expect(MachineFailureDomain(&infrastructurev1beta2.XOMachine{}, &clusterv1.Machine{})).To(BeEmpty())
	})
})

var _ = Describe("ResolveHostID", func() {
	var (
		ctrl     *gomock.Controller
		ctx      context.Context
		mockHost *k8smocks.MockHost
		xo       *xok8scommon.XoClient
		poolID   uuid.UUID
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		ctx = context.Background()
		mockHost = k8smocks.NewMockHost(ctrl)
		mockLib := k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().Host().Return(mockHost).AnyTimes()
		xo = &xok8scommon.XoClient{Client: mockLib}
		poolID = uuid.Must(uuid.NewV4())
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	host := func(name string, pool uuid.UUID) *payloads.Host {
		return &payloads.Host{ID: uuid.Must(uuid.NewV4()), NameLabel: name, PoolID: pool}
	}

	It("returns HostID directly when provided, without an API call", func() {
		hostID := uuid.Must(uuid.NewV4())
		id, err := ResolveHostID(ctx, xo, hostID.String(), "", poolID)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(Equal(hostID))
	})

	It("returns an error when HostID is an invalid UUID", func() {
		_, err := ResolveHostID(ctx, xo, "not-a-uuid", "", poolID)
		Expect(err).To(MatchError(ContainSubstring("invalid host ID")))
	})

	It("looks up by HostName: the exact name, in the pool", func() {
		wanted := host("xcp-1", poolID)
		mockHost.EXPECT().GetAll(ctx, 0, `name_label:"xcp-1"`).Return([]*payloads.Host{
			host("xcp-10", poolID),                 // the filter is a search
			host("xcp-1", uuid.Must(uuid.NewV4())), // another pool
			wanted,
		}, nil)

		id, err := ResolveHostID(ctx, xo, "", "xcp-1", poolID)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(Equal(wanted.ID))
	})

	It("returns an error when no host of the pool has the name", func() {
		mockHost.EXPECT().GetAll(ctx, 0, gomock.Any()).Return([]*payloads.Host{host("xcp-1", uuid.Must(uuid.NewV4()))}, nil)

		_, err := ResolveHostID(ctx, xo, "", "xcp-1", poolID)
		Expect(err).To(MatchError(ContainSubstring("not found")))
	})

	It("returns an error when several hosts of the pool have the name", func() {
		mockHost.EXPECT().GetAll(ctx, 0, gomock.Any()).Return([]*payloads.Host{host("xcp-1", poolID), host("xcp-1", poolID)}, nil)

		_, err := ResolveHostID(ctx, xo, "", "xcp-1", poolID)
		Expect(err).To(MatchError(ContainSubstring("set hostID")))
	})

	It("returns an error when neither HostID nor HostName is set", func() {
		_, err := ResolveHostID(ctx, xo, "", "", poolID)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("FailureDomainHost", func() {
	var (
		ctx     context.Context
		scheme  *runtime.Scheme
		hostID  uuid.UUID
		objects func() *fake.ClientBuilder
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
		Expect(infrastructurev1beta2.AddToScheme(scheme)).To(Succeed())
		hostID = uuid.Must(uuid.NewV4())
		objects = func() *fake.ClientBuilder {
			return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				&clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "default"},
					Spec: clusterv1.ClusterSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{Kind: "XOCluster", Name: "my-xo-cluster"},
					},
				},
				&infrastructurev1beta2.XOCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "my-xo-cluster", Namespace: "default"},
					Spec: infrastructurev1beta2.XOClusterSpec{
						FailureDomains: []infrastructurev1beta2.XOFailureDomain{
							{Name: "host-a", HostID: hostID.String()},
						},
					},
				},
			)
		}
	})

	machine := func(domain string) *clusterv1.Machine {
		return &clusterv1.Machine{Spec: clusterv1.MachineSpec{ClusterName: "my-cluster", FailureDomain: domain}}
	}
	xoMachine := &infrastructurev1beta2.XOMachine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}

	It("returns nil when the machine has no failure domain", func() {
		id, err := FailureDomainHost(ctx, objects().Build(), nil, xoMachine, machine(""), uuid.Nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(BeNil())
	})

	It("returns the host of the machine's failure domain", func() {
		id, err := FailureDomainHost(ctx, objects().Build(), nil, xoMachine, machine("host-a"), uuid.Nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(HaveValue(Equal(hostID)))
	})

	It("ignores the domain when the XOCluster declares none", func() {
		bare := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "my-cluster", Namespace: "default"},
				Spec: clusterv1.ClusterSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{Kind: "XOCluster", Name: "my-xo-cluster"},
				},
			},
			&infrastructurev1beta2.XOCluster{ObjectMeta: metav1.ObjectMeta{Name: "my-xo-cluster", Namespace: "default"}},
		).Build()
		id, err := FailureDomainHost(ctx, bare, nil, xoMachine, machine("pool-a"), uuid.Nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(BeNil())
	})

	It("returns an error when the XOCluster does not declare the domain", func() {
		_, err := FailureDomainHost(ctx, objects().Build(), nil, xoMachine, machine("host-z"), uuid.Nil)
		Expect(err).To(MatchError(ContainSubstring("not in the spec.failureDomains")))
	})
})

var _ = Describe("placement of the VM", func() {
	var (
		ctrl     *gomock.Controller
		ctx      context.Context
		mockVM   *k8smocks.MockVM
		mockTask *MockTask
		xo       *xok8scommon.XoClient
		hostID   uuid.UUID
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		ctx = context.Background()
		mockVM = k8smocks.NewMockVM(ctrl)
		mockTask = NewMockTask(ctrl)
		mockLib := k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().VM().Return(mockVM).AnyTimes()
		mockLib.EXPECT().Task().Return(mockTask).AnyTimes()
		xo = &xok8scommon.XoClient{Client: mockLib}
		hostID = uuid.Must(uuid.NewV4())
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("creates the VM with the host of its failure domain as affinity host", func() {
		params := buildCreateParams(uuid.Must(uuid.NewV4()), "vm", "", nil, "marker", &hostID)
		Expect(params.Affinity).To(HaveValue(Equal(hostID.String())))
	})

	It("creates the VM without affinity host when the machine has no failure domain", func() {
		params := buildCreateParams(uuid.Must(uuid.NewV4()), "vm", "", nil, "marker", nil)
		Expect(params.Affinity).To(BeNil())
	})

	It("starts the VM on the host of its failure domain", func() {
		vm := &payloads.VM{ID: uuid.Must(uuid.NewV4()), PowerState: payloads.PowerStateHalted}
		mockVM.EXPECT().Start(ctx, vm.ID, &hostID).Return("task-1", nil)
		mockTask.EXPECT().Wait(ctx, "task-1").Return(&payloads.Task{Status: payloads.Success}, nil)
		mockVM.EXPECT().GetByID(ctx, vm.ID).Return(&payloads.VM{ID: vm.ID, PowerState: payloads.PowerStateRunning}, nil)

		_, started, err := StartVM(ctx, nil, xo, &infrastructurev1beta2.XOMachine{}, vm, &hostID)
		Expect(err).NotTo(HaveOccurred())
		Expect(started).To(BeTrue())
	})

	It("lets Xen Orchestra choose the host without failure domain", func() {
		vm := &payloads.VM{ID: uuid.Must(uuid.NewV4()), PowerState: payloads.PowerStateHalted}
		mockVM.EXPECT().Start(ctx, vm.ID, nil).Return("task-1", nil)
		mockTask.EXPECT().Wait(ctx, "task-1").Return(&payloads.Task{Status: payloads.Success}, nil)
		mockVM.EXPECT().GetByID(ctx, vm.ID).Return(&payloads.VM{ID: vm.ID, PowerState: payloads.PowerStateRunning}, nil)

		_, _, err := StartVM(ctx, nil, xo, &infrastructurev1beta2.XOMachine{}, vm, nil)
		Expect(err).NotTo(HaveOccurred())
	})
})
