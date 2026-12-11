/*
Copyright 2026.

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
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/pmalan/mikrotik-rose-csi/driver"
	storagev1 "github.com/pmalan/mikrotik-rose-csi/operator/api/v1"
)

var _ = Describe("MikrotikRoseStorage Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "test-resource"

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: "default",
		}
		mikrotikrosestorage := &storagev1.MikrotikRoseStorage{}

		// newReconciler builds a reconciler with an injected probe so the
		// suite never dials a real router.
		newReconciler := func(probe func(context.Context, *driver.Config) error) *MikrotikRoseStorageReconciler {
			return &MikrotikRoseStorageReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				probe:  probe,
			}
		}

		// reconcileOnce reconciles the test resource with an explicit probe.
		reconcileOnce := func(probe func(context.Context, *driver.Config) error) {
			_, err := newReconciler(probe).Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
		}

		BeforeEach(func() {
			err := k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)
			if err != nil && k8serrors.IsNotFound(err) {
				resource := &storagev1.MikrotikRoseStorage{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: "default",
					},
					Spec: storagev1.MikrotikRoseStorageSpec{
						Host:     "10.0.1.1",
						User:     "csi",
						Password: "test-password",
						Storage:  "storage",
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &storagev1.MikrotikRoseStorage{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			if err == nil {
				Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			}
		})

		It("should report Valid when the config validates and the probe succeeds", func() {
			By("reconciling with a successful probe")
			_, err := newReconciler(func(context.Context, *driver.Config) error { return nil }).Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			By("checking the status phase")
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
				return mikrotikrosestorage.Status.Phase
			}).Should(Equal(storagev1.PhaseValid))
			Expect(mikrotikrosestorage.Status.Message).To(ContainSubstring("valid"))
		})

		It("should report Invalid when the driver validation rejects the spec", func() {
			By("patching the CR with an unsupported fsType (rejected by ValidateNode)")
			patch := []byte(`{"spec":{"fsType":"btrfs"}}`)
			Expect(k8sClient.Patch(ctx, mikrotikrosestorage, client.RawPatch(types.MergePatchType, patch))).To(Succeed())

			By("reconciling with a probe that must never run")
			probeCalled := false
			_, err := newReconciler(func(context.Context, *driver.Config) error {
				probeCalled = true
				return nil
			}).Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(probeCalled).To(BeFalse(), "the router must not be probed when validation fails")

			By("checking the status phase")
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
				return mikrotikrosestorage.Status.Phase
			}).Should(Equal(storagev1.PhaseInvalid))
			Expect(mikrotikrosestorage.Status.Message).To(ContainSubstring("filesystem type"))
		})

		It("should report Unreachable when the probe fails", func() {
			By("reconciling with a failing probe")
			_, err := newReconciler(func(context.Context, *driver.Config) error {
				return errors.New("connection refused")
			}).Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			By("checking the status phase")
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
				return mikrotikrosestorage.Status.Phase
			}).Should(Equal(storagev1.PhaseUnreachable))
			Expect(mikrotikrosestorage.Status.Message).To(ContainSubstring("connection refused"))
		})

		It("should not rewrite status when nothing changed", func() {
			By("reconciling twice with the same outcome")
			probe := func(context.Context, *driver.Config) error { return nil }
			reconcileOnce(probe)
			Eventually(func() string {
				Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
				return mikrotikrosestorage.Status.Phase
			}).Should(Equal(storagev1.PhaseValid))

			// Capture the resourceVersion, reconcile again, and confirm the
			// object was NOT updated (no status write => no rv bump).
			var rv1 string
			Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
			rv1 = mikrotikrosestorage.ResourceVersion

			reconcileOnce(probe)

			var rv2 string
			Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
			rv2 = mikrotikrosestorage.ResourceVersion
			Expect(rv2).To(Equal(rv1), "status must not be rewritten when the verdict is unchanged")
		})

		It("should tolerate a deleted CR", func() {
			By("deleting the resource")
			Expect(k8sClient.Get(ctx, typeNamespacedName, mikrotikrosestorage)).To(Succeed())
			Expect(k8sClient.Delete(ctx, mikrotikrosestorage)).To(Succeed())

			By("reconciling the vanished resource without error")
			_, err := newReconciler(nil).Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

var _ = Describe("convertSpecToDriverConfig", func() {
	It("should apply defaults and normalization for a minimal spec", func() {
		cfg := convertSpecToDriverConfig(storagev1.MikrotikRoseStorageSpec{
			Host:     "10.0.1.1",
			User:     "csi",
			Password: "secret",
		})
		Expect(cfg.Port).To(Equal(22))
		Expect(cfg.NVMeTCPPort).To(Equal(4420))
		Expect(cfg.FSType).To(Equal("ext4"))
		Expect(cfg.Transport).To(Equal(driver.TransportSSH))
		Expect(cfg.Storage).To(Equal("storage"))
		Expect(cfg.Subvol).To(Equal("k8s-vols"))
		Expect(cfg.Prefix).To(Equal("ocp"))
		Expect(cfg.NFSSubvol).To(Equal("k8s-nfs-vols"))
		// NormalizeConfig derives the iSCSI portal from the host.
		Expect(cfg.TargetPortal).To(Equal("10.0.1.1:3260"))
	})

	It("should let explicit spec values win and normalize the transport", func() {
		cfg := convertSpecToDriverConfig(storagev1.MikrotikRoseStorageSpec{
			Host:            "router.example",
			Port:            8728,
			User:            "admin",
			Password:        "secret",
			Transport:       "api",
			Storage:         "sata1",
			Subvol:          "k8s",
			NamePrefix:      "pvc",
			TargetPortal:    "192.168.1.1:3260",
			NVMeTCPPort:     4421,
			FSType:          "xfs",
			NFSStorage:      "sata1",
			NFSExportRoot:   "sata2",
			NFSMountOptions: "noac",
		})
		Expect(cfg.Port).To(Equal(8728))
		Expect(cfg.Transport).To(Equal(driver.TransportAPI))
		Expect(cfg.Storage).To(Equal("sata1"))
		Expect(cfg.Subvol).To(Equal("k8s"))
		Expect(cfg.Prefix).To(Equal("pvc"))
		Expect(cfg.TargetPortal).To(Equal("192.168.1.1:3260"))
		Expect(cfg.NVMeTCPPort).To(Equal(4421))
		Expect(cfg.FSType).To(Equal("xfs"))
		Expect(cfg.NFSStorage).To(Equal("sata1"))
		Expect(cfg.NFSExportRoot).To(Equal("sata2"))
		Expect(cfg.NFSMountOptions).To(Equal("noac"))
	})

	It("should produce a config that passes driver validation", func() {
		cfg := convertSpecToDriverConfig(storagev1.MikrotikRoseStorageSpec{
			Host:     "10.0.1.1",
			User:     "csi",
			Password: "secret",
		})
		Expect(cfg.ValidateController()).To(Succeed())
		Expect(cfg.ValidateNode()).To(Succeed())
	})
})

var _ = Describe("validateConfig", func() {
	It("should join controller and node validation errors", func() {
		// Empty host fails BOTH validations; the joined message must
		// surface both so the CR status explains everything at once.
		err := validateConfig(&driver.Config{})
		Expect(err).NotTo(BeNil())
		var joined interface{ Unwrap() []error }
		Expect(errors.As(err, &joined)).To(BeTrue())
		Expect(joined.Unwrap()).To(HaveLen(2))
	})
})
