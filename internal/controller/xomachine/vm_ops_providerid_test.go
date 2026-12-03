package xomachine

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrastructurev1beta2 "github.com/vatesfr/cluster-api-provider-vates/api/v1beta2"
)

var _ = Describe("saveProviderID", func() {
	const (
		running = "xenorchestra://pool/running-vm"
		second  = "xenorchestra://pool/second-vm"
	)

	var (
		scheme *runtime.Scheme
		ctx    context.Context
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(infrastructurev1beta2.AddToScheme(scheme)).To(Succeed())
		ctx = context.Background()
	})

	saved := func(spec *string) (*infrastructurev1beta2.XOMachine, error) {
		xoMachine := &infrastructurev1beta2.XOMachine{
			ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
			Spec:       infrastructurev1beta2.XOMachineSpec{ProviderID: spec},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(xoMachine).WithObjects(xoMachine).Build()
		err := saveProviderID(ctx, c, xoMachine, second)
		stored := &infrastructurev1beta2.XOMachine{}
		Expect(c.Get(ctx, types.NamespacedName{Name: "test", Namespace: "default"}, stored)).To(Succeed())
		return stored, err
	}

	It("records the providerID of a new VM in spec and status", func() {
		stored, err := saved(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Spec.ProviderID).To(HaveValue(Equal(second)))
		Expect(stored.Status.ProviderID).To(HaveValue(Equal(second)))
	})

	// spec.providerID names the VM the machine already has: Cluster API copies
	// it into the Machine and matches the Node with it
	It("never replaces another spec.providerID", func() {
		existing := running
		stored, err := saved(&existing)
		Expect(err).To(MatchError(ContainSubstring("refusing to replace spec.providerID")))
		Expect(stored.Spec.ProviderID).To(HaveValue(Equal(running)))
		Expect(stored.Status.ProviderID).To(BeNil())
	})

	It("accepts the same providerID again", func() {
		same := second
		stored, err := saved(&same)
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Status.ProviderID).To(HaveValue(Equal(second)))
	})
})
