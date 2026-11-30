package bootstrap

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	xoclient "github.com/vatesfr/xenorchestra-go-sdk/client"
	xok8scommon "github.com/vatesfr/xenorchestra-k8s-common"
	k8smocks "github.com/vatesfr/xenorchestra-k8s-common/mocks"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

var _ = Describe("Build", func() {
	It("passes the payload through and writes the cidata placeholder by default", func() {
		deps := Dependencies{
			XOMachine:     &infrastructurev1beta2.XOMachine{},
			BootstrapData: []byte("version: v1alpha1\n"),
		}
		result, err := Build(context.Background(), deps, Behavior{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(Equal("version: v1alpha1\n"))
		// The placeholder is what makes Xen Orchestra label the config drive
		// "cidata", the only label a pass-through guest platform looks for.
		Expect(result.NetworkConfig).NotTo(BeNil())
		Expect(*result.NetworkConfig).To(Equal("#"))
	})

	It("writes no network config for a cloud-init payload with no guest config", func() {
		deps := Dependencies{
			XOMachine:     &infrastructurev1beta2.XOMachine{},
			BootstrapData: []byte("#cloud-config\n"),
		}
		result, err := Build(context.Background(), deps, Behavior{Format: infrastructurev1beta2.BootstrapFormatCloudInit})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.NetworkConfig).To(BeNil())
	})

	It("returns the guest network config when one is set", func() {
		deps := Dependencies{XOMachine: &infrastructurev1beta2.XOMachine{
			Spec: infrastructurev1beta2.XOMachineSpec{
				NetworkConfig: &infrastructurev1beta2.NetworkConfig{GuestConfig: "network: {version: 2}"},
			},
		}}
		result, err := Build(context.Background(), deps, Behavior{})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.NetworkConfig).NotTo(BeNil())
		Expect(*result.NetworkConfig).To(Equal("network: {version: 2}"))
	})

	It("leaves a passthrough payload untouched", func() {
		deps := Dependencies{
			XOMachine:     &infrastructurev1beta2.XOMachine{},
			BootstrapData: []byte("version: v1alpha1\nmachine:\n  type: controlplane\n"),
		}
		result, err := Build(context.Background(), deps, Behavior{Format: infrastructurev1beta2.BootstrapFormatPassthrough})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(Equal("version: v1alpha1\nmachine:\n  type: controlplane\n"))
	})

	It("merges the XO user SSH keys for a cloud-init behavior when the cluster asks", func() {
		ctrl := gomock.NewController(GinkgoT())
		defer ctrl.Finish()

		mockV1 := NewMockXOClient(ctrl)
		mockLib := k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().SharedV1Client().Return(mockV1, nil).AnyTimes()

		scheme := runtime.NewScheme()
		Expect(clusterv1.AddToScheme(scheme)).To(Succeed())
		Expect(infrastructurev1beta2.AddToScheme(scheme)).To(Succeed())

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			&clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
				Spec: clusterv1.ClusterSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						Kind: "XOCluster",
						Name: "demo-xo",
					},
				},
			},
			&infrastructurev1beta2.XOCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "demo-xo", Namespace: "default"},
				Spec:       infrastructurev1beta2.XOClusterSpec{InjectSSHKeys: true},
			},
		).Build()

		mockV1.EXPECT().GetCurrentUser().Return(&xoclient.User{
			Preferences: xoclient.Preferences{
				SshKeys: []xoclient.SshKey{{Key: "ssh-rsa AAA test"}},
			},
		}, nil)

		deps := Dependencies{
			Client:        fakeClient,
			XOClient:      &xok8scommon.XoClient{Client: mockLib},
			BootstrapData: []byte("#cloud-config\n"),
			Machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "demo-cp",
					Namespace: "default",
					Labels:    map[string]string{"cluster.x-k8s.io/cluster-name": "demo"},
				},
			},
			XOMachine: &infrastructurev1beta2.XOMachine{
				ObjectMeta: metav1.ObjectMeta{Name: "demo-cp", Namespace: "default"},
			},
		}

		result, err := Build(context.Background(), deps, Behavior{Format: infrastructurev1beta2.BootstrapFormatCloudInit})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(ContainSubstring("ssh-rsa AAA test"))
	})

	It("injects kube-vip from the cluster policy, with no machine-level flag", func() {
		result, err := Build(context.Background(), kubeVIPTestDeps(), Behavior{Format: infrastructurev1beta2.BootstrapFormatCloudInit})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(ContainSubstring("kube-vip-pre.sh"))
		Expect(result.CloudConfig).To(ContainSubstring(kubeVIPTestVIP))
		Expect(result.CloudConfig).To(HavePrefix("#cloud-config\n"), "a payload without a template header gains none")
	})

	It("keeps the jinja template header through the kube-vip injection", func() {
		deps := kubeVIPTestDeps()
		deps.BootstrapData = append([]byte(jinjaHeader), deps.BootstrapData...)

		result, err := Build(context.Background(), deps, Behavior{Format: infrastructurev1beta2.BootstrapFormatCloudInit})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(HavePrefix(jinjaHeader + "#cloud-config\n"))
		Expect(result.CloudConfig).To(ContainSubstring("kube-vip-pre.sh"))
	})

	It("keeps the jinja template header through the SSH key and kube-vip injections", func() {
		ctrl := gomock.NewController(GinkgoT())
		defer ctrl.Finish()
		mockV1 := NewMockXOClient(ctrl)
		mockLib := k8smocks.NewMockLibrary(ctrl)
		mockLib.EXPECT().SharedV1Client().Return(mockV1, nil).AnyTimes()
		mockV1.EXPECT().GetCurrentUser().Return(&xoclient.User{
			Preferences: xoclient.Preferences{SshKeys: []xoclient.SshKey{{Key: "ssh-rsa AAA test"}}},
		}, nil)

		deps := kubeVIPTestDeps()
		deps.XOClient = &xok8scommon.XoClient{Client: mockLib}
		deps.BootstrapData = append([]byte(jinjaHeader), deps.BootstrapData...)
		xoCluster := &infrastructurev1beta2.XOCluster{}
		Expect(deps.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "demo-xo"}, xoCluster)).To(Succeed())
		xoCluster.Spec.InjectSSHKeys = true
		Expect(deps.Client.Update(context.Background(), xoCluster)).To(Succeed())

		result, err := Build(context.Background(), deps, Behavior{Format: infrastructurev1beta2.BootstrapFormatCloudInit})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).To(HavePrefix(jinjaHeader + "#cloud-config\n"))
		Expect(result.CloudConfig).To(ContainSubstring("ssh-rsa AAA test"))
		Expect(result.CloudConfig).To(ContainSubstring("kube-vip-pre.sh"))
	})

	It("leaves a passthrough payload untouched even when the cluster uses kube-vip", func() {
		result, err := Build(context.Background(), kubeVIPTestDeps(), Behavior{Format: infrastructurev1beta2.BootstrapFormatPassthrough})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.CloudConfig).NotTo(ContainSubstring("kube-vip"))
	})
})

const kubeVIPTestVIP = "192.168.1.240"

// jinjaHeader is the first line CABPK writes in every cloud-init user-data.
const jinjaHeader = "## template: jinja\n"

// kubeVIPTestDeps returns Dependencies for a control plane Machine whose cluster
// requests kube-vip. The payload is a minimal kubeadm cloud-config.
func kubeVIPTestDeps() Dependencies {
	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrastructurev1beta2.AddToScheme(scheme)

	lb := "kube-vip"
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{Kind: "XOCluster", Name: "demo-xo"},
			},
		},
		&infrastructurev1beta2.XOCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-xo", Namespace: "default"},
			Spec: infrastructurev1beta2.XOClusterSpec{
				ControlPlaneLB:       &lb,
				ControlPlaneEndpoint: &infrastructurev1beta2.APIEndpoint{Host: kubeVIPTestVIP, Port: 6443},
			},
		},
	).Build()

	return Dependencies{
		Client:        fakeClient,
		BootstrapData: []byte("#cloud-config\nruncmd:\n  - kubeadm init --config /etc/kubernetes/kubeadm-config.yaml\n"),
		Machine: &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "demo-cp",
				Namespace: "default",
				Labels: map[string]string{
					"cluster.x-k8s.io/cluster-name":    "demo",
					clusterv1.MachineControlPlaneLabel: "",
				},
			},
		},
		XOMachine: &infrastructurev1beta2.XOMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "demo-cp", Namespace: "default"},
		},
	}
}
