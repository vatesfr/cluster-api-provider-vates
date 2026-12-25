package xomachine

import (
	"context"
	"errors"

	"github.com/gofrs/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	xoclient "github.com/vatesfr/xenorchestra-go-sdk/client"
	"github.com/vatesfr/xenorchestra-go-sdk/pkg/payloads"
	xok8scommon "github.com/vatesfr/xenorchestra-k8s-common"
	k8smocks "github.com/vatesfr/xenorchestra-k8s-common/mocks"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

var _ = Describe("ManageVIFs", func() {
	var (
		ctrl    *gomock.Controller
		mockV1  *MockXOClient
		mockLib *k8smocks.MockLibrary
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockV1 = NewMockXOClient(ctrl)
		mockLib = k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().V1Client().Return(mockV1).AnyTimes()
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("does nothing when NetworkConfig is nil", func() {
		err := ManageVIFs(context.Background(), nil, &infrastructurev1beta2.XOMachine{}, &payloads.VM{})
		Expect(err).NotTo(HaveOccurred())
	})

	It("does nothing when Networks is empty", func() {
		err := ManageVIFs(context.Background(), nil, &infrastructurev1beta2.XOMachine{
			Spec: infrastructurev1beta2.XOMachineSpec{
				NetworkConfig: &infrastructurev1beta2.NetworkConfig{},
			},
		}, &payloads.VM{})
		Expect(err).NotTo(HaveOccurred())
	})

	It("reconnects disconnected VIFs", func() {
		vmUUID := uuid.Must(uuid.NewV4())
		mockV1.EXPECT().
			GetVIFs(&xoclient.Vm{Id: vmUUID.String()}).
			Return([]xoclient.VIF{
				{Id: "vif-1", Attached: false, Network: "net-1"},
				{Id: "vif-2", Attached: true, Network: "net-2"},
			}, nil)

		mockV1.EXPECT().
			ConnectVIF(&xoclient.VIF{Id: "vif-1", Attached: false, Network: "net-1"}).
			Return(nil)

		err := ManageVIFs(context.Background(), &xok8scommon.XoClient{Client: mockLib},
			&infrastructurev1beta2.XOMachine{
				Spec: infrastructurev1beta2.XOMachineSpec{
					NetworkConfig: &infrastructurev1beta2.NetworkConfig{
						Networks: []infrastructurev1beta2.Network{{NetworkID: "net-1"}},
					},
				},
			}, &payloads.VM{ID: vmUUID})
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("CreateVM networks", func() {
	const vmName = "demo-md-0-abcde"

	var (
		ctx        context.Context
		mockV1     *MockXOClient
		mockVM     *k8smocks.MockVM
		xoClient   *xok8scommon.XoClient
		fakeClient client.Client
		poolID     uuid.UUID
		xoMachine  *infrastructurev1beta2.XOMachine
	)

	BeforeEach(func() {
		ctx = context.Background()
		ctrl := gomock.NewController(GinkgoT())
		mockV1 = NewMockXOClient(ctrl)
		mockVM = k8smocks.NewMockVM(ctrl)
		mockLib := k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().V1Client().Return(mockV1).AnyTimes()
		mockLib.EXPECT().VM().Return(mockVM).AnyTimes()
		xoClient = &xok8scommon.XoClient{Client: mockLib}
		poolID = uuid.Must(uuid.NewV4())

		xoMachine = &infrastructurev1beta2.XOMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "default", UID: "machine-uid"},
			Spec: infrastructurev1beta2.XOMachineSpec{
				NetworkConfig: &infrastructurev1beta2.NetworkConfig{
					Networks: []infrastructurev1beta2.Network{{NetworkID: "net-1"}, {Name: "storage"}},
				},
			},
		}
		scheme := runtime.NewScheme()
		Expect(infrastructurev1beta2.AddToScheme(scheme)).To(Succeed())
		fakeClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(xoMachine).
			WithObjects(xoMachine).
			Build()
	})

	createVM := func() (*payloads.VM, error) {
		return CreateVM(ctx, fakeClient, xoClient, xoMachine, poolID, uuid.Must(uuid.NewV4()),
			"#cloud-config", nil, vmName, "", nil)
	}

	It("creates the VM with one VIF per network, in order", func() {
		mockVM.EXPECT().GetAll(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
		mockV1.EXPECT().
			GetNetwork(xoclient.Network{NameLabel: "storage", PoolId: poolID.String()}).
			Return(&xoclient.Network{Id: "net-2"}, nil)
		var params *payloads.CreateVMParams
		mockVM.EXPECT().Create(gomock.Any(), poolID, gomock.Any()).
			DoAndReturn(func(_ context.Context, _ uuid.UUID, p *payloads.CreateVMParams) (*payloads.VM, error) {
				params = p
				return &payloads.VM{ID: uuid.Must(uuid.NewV4()), NameLabel: vmName}, nil
			})

		_, err := createVM()
		Expect(err).NotTo(HaveOccurred())
		Expect(params.VIFs).To(Equal([]payloads.VIFParams{
			{Device: ptr.To("0"), Network: ptr.To("net-1")},
			{Device: ptr.To("1"), Network: ptr.To("net-2")},
		}))
	})

	It("does not create the VM when a network cannot be resolved", func() {
		mockVM.EXPECT().GetAll(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil)
		mockV1.EXPECT().GetNetwork(gomock.Any()).Return(nil, errors.New("no such network"))
		mockVM.EXPECT().Create(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		vm, err := createVM()
		Expect(err).To(MatchError(ContainSubstring(`networks[1]: network "storage" not found`)))
		Expect(vm).To(BeNil())

		stored := &infrastructurev1beta2.XOMachine{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(xoMachine), stored)).To(Succeed())
		ready := meta.FindStatusCondition(stored.Status.Conditions, "Ready")
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("NetworkNotFound"))
		Expect(ready.Message).To(ContainSubstring("storage"))
	})

	It("adopts an existing VM without resolving its networks", func() {
		existing := &payloads.VM{ID: uuid.Must(uuid.NewV4()), NameLabel: vmName, NameDescription: vmMarker(xoMachine)}
		mockVM.EXPECT().GetAll(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*payloads.VM{existing}, nil)
		mockV1.EXPECT().GetNetwork(gomock.Any()).Return(nil, errors.New("no such network")).Times(0)

		vm, err := createVM()
		Expect(err).NotTo(HaveOccurred())
		Expect(vm.ID).To(Equal(existing.ID))
	})
})

var _ = Describe("ResolveVMIP", func() {
	var (
		ctrl    *gomock.Controller
		mockV1  *MockXOClient
		mockLib *k8smocks.MockLibrary
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		mockV1 = NewMockXOClient(ctrl)
		mockLib = k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().V1Client().Return(mockV1).AnyTimes()
	})

	AfterEach(func() {
		ctrl.Finish()
	})

	It("returns MainIpAddress when it is an IPv4 address", func() {
		vm := &payloads.VM{ID: uuid.Must(uuid.NewV4()), MainIpAddress: "192.168.1.42"}
		ip := ResolveVMIP(context.Background(), &xok8scommon.XoClient{Client: mockLib}, vm)
		Expect(ip).To(Equal("192.168.1.42"))
	})

	It("falls back to V1 addresses when MainIpAddress is fe80:", func() {
		vmID := uuid.Must(uuid.NewV4())
		mockV1.EXPECT().
			GetVm(xoclient.Vm{Id: vmID.String()}).
			Return(&xoclient.Vm{Addresses: map[string]string{"0": "192.168.1.42"}}, nil)

		vm := &payloads.VM{ID: vmID, MainIpAddress: "fe80::1"}
		ip := ResolveVMIP(context.Background(), &xok8scommon.XoClient{Client: mockLib}, vm)
		Expect(ip).To(Equal("192.168.1.42"))
	})
})
