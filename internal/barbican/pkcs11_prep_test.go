package barbican

import (
	"testing"

	. "github.com/onsi/gomega" //revive:disable:dot-imports

	barbicanv1beta1 "github.com/openstack-k8s-operators/barbican-operator/api/v1beta1"
	"github.com/openstack-k8s-operators/lib-common/modules/users"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// testPKCS11PrepInstance returns a minimal Barbican CR that exercises
// PKCS11PrepJob. It is deliberately not defaulted through the webhook: the
// job builder must not depend on defaulting to produce a hardened pod.
func testPKCS11PrepInstance() *barbicanv1beta1.Barbican {
	return &barbicanv1beta1.Barbican{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "barbican",
			Namespace: "openstack",
		},
		Spec: barbicanv1beta1.BarbicanSpec{
			BarbicanSpecBase: barbicanv1beta1.BarbicanSpecBase{
				BarbicanTemplate: barbicanv1beta1.BarbicanTemplate{
					EnabledSecretStores: []barbicanv1beta1.SecretStore{
						barbicanv1beta1.SecretStorePKCS11,
					},
					//nolint:gosec // G101: fixture references to Secret names, not credentials
					PKCS11: &barbicanv1beta1.BarbicanPKCS11Template{
						LoginSecret: "pkcs11-login",
						//nolint:gosec // G101: fixture reference to a Secret name
						ClientDataSpec: barbicanv1beta1.ClientDataSpec{
							ClientDataSecret: "pkcs11-client-data",
						},
					},
				},
			},
			BarbicanAPI: barbicanv1beta1.BarbicanAPITemplate{
				ContainerImage: "quay.io/podified-antelope-centos9/openstack-barbican:current-podified",
			},
		},
	}
}

func TestPKCS11PrepJobPodSecurityContext(t *testing.T) {
	tests := []struct {
		name string
		// instance being reconciled; the builder must harden every flavour of it
		instance func() *barbicanv1beta1.Barbican
	}{
		{
			name:     "pkcs11 secret store enabled",
			instance: testPKCS11PrepInstance,
		},
		{
			name: "pkcs11 with custom client data path",
			instance: func() *barbicanv1beta1.Barbican {
				instance := testPKCS11PrepInstance()
				instance.Spec.PKCS11.ClientDataPath = "/opt/hsm"
				return instance
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			instance := tt.instance()
			job := PKCS11PrepJob(instance, map[string]string{"app": "barbican"}, map[string]string{})

			podSpec := job.Spec.Template.Spec

			// The pod must be admissible under the nonroot-v2 SCC: a fixed
			// non-root UID/GID, RunAsNonRoot, and an FSGroup so mounted
			// Secret content is group-readable without any root chown.
			g.Expect(podSpec.SecurityContext).NotTo(BeNil())
			g.Expect(podSpec.SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			g.Expect(podSpec.SecurityContext.RunAsUser).To(HaveValue(Equal(users.BarbicanUID)))
			g.Expect(podSpec.SecurityContext.RunAsGroup).To(HaveValue(Equal(users.BarbicanGID)))
			g.Expect(podSpec.SecurityContext.FSGroup).To(HaveValue(Equal(users.BarbicanGID)))
			g.Expect(podSpec.SecurityContext.SeccompProfile).NotTo(BeNil())
			g.Expect(podSpec.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))

			// No privileged pod-level escape hatches.
			g.Expect(podSpec.HostNetwork).To(BeFalse())
			g.Expect(podSpec.HostPID).To(BeFalse())
			g.Expect(podSpec.HostIPC).To(BeFalse())

			// The job never needs the service account token.
			g.Expect(podSpec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			g.Expect(podSpec.ServiceAccountName).To(Equal(instance.RbacResourceName()))

			g.Expect(podSpec.Containers).To(HaveLen(1))
			container := podSpec.Containers[0]

			g.Expect(container.Image).To(Equal(instance.Spec.BarbicanAPI.ContainerImage))
			g.Expect(container.SecurityContext).NotTo(BeNil())
			g.Expect(container.SecurityContext.RunAsNonRoot).To(HaveValue(BeTrue()))
			g.Expect(container.SecurityContext.RunAsUser).To(HaveValue(Equal(users.BarbicanUID)))
			g.Expect(container.SecurityContext.RunAsGroup).To(HaveValue(Equal(users.BarbicanGID)))
			g.Expect(container.SecurityContext.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
			g.Expect(container.SecurityContext.Privileged).To(BeNil())
			g.Expect(container.SecurityContext.Capabilities).NotTo(BeNil())
			g.Expect(container.SecurityContext.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
			g.Expect(container.SecurityContext.Capabilities.Add).To(BeEmpty())
			g.Expect(container.SecurityContext.SeccompProfile).NotTo(BeNil())
			g.Expect(container.SecurityContext.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
		})
	}
}

// TestPKCS11PrepJobRunsThePrepScript guards the wiring the security context
// above is asserted on: the job must run generate_pkcs11_keys.sh via /bin/bash
// (scripts Secret mode 0740 is group-readable but not group-executable under
// FSGroup) with only read-only mounts, so no writable volume can require root
// ownership.
func TestPKCS11PrepJobRunsThePrepScript(t *testing.T) {
	g := NewWithT(t)

	instance := testPKCS11PrepInstance()
	job := PKCS11PrepJob(instance, map[string]string{"app": "barbican"}, map[string]string{})

	podSpec := job.Spec.Template.Spec
	g.Expect(job.Name).To(Equal("barbican-pkcs11-prep"))
	g.Expect(job.Namespace).To(Equal("openstack"))
	g.Expect(podSpec.Containers[0].Command).To(ConsistOf(
		"/bin/bash",
		ScriptMountPoint+"/generate_pkcs11_keys.sh",
	))

	// Every mounted Secret volume is read-only: the prep job creates the
	// MKEK/HMAC keys inside the HSM, it never writes them to a volume the
	// API pods (or anything else) later reads.
	secretVolumes := map[string]bool{}
	for _, volume := range podSpec.Volumes {
		if volume.Secret != nil {
			secretVolumes[volume.Name] = true
		}
	}
	g.Expect(secretVolumes).To(HaveKey(ScriptVolume))
	g.Expect(secretVolumes).To(HaveKey(PKCS11ClientDataVolume))
	g.Expect(secretVolumes).To(HaveKey(PKCS11ConfigVolume))

	for _, mount := range podSpec.Containers[0].VolumeMounts {
		if secretVolumes[mount.Name] {
			g.Expect(mount.ReadOnly).To(BeTrue(), "volume mount %q must be read-only", mount.Name)
		}
	}
}
