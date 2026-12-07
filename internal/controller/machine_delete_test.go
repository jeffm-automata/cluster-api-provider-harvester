/*
Copyright 2025 SUSE.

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
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kubevirtv1 "kubevirt.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	infrav1 "github.com/rancher-sandbox/cluster-api-provider-harvester/api/v1beta1"
	hvfake "github.com/rancher-sandbox/cluster-api-provider-harvester/pkg/clientset/versioned/fake"
)

const deleteTestKubeconfig = `apiVersion: v1
kind: Config
clusters:
- name: c1
  cluster:
    server: https://192.0.2.1:6443
contexts:
- name: c1
  context: {cluster: c1, user: c1}
current-context: c1
users:
- name: c1
  user: {token: not-a-token}
`

// Deleting a 3 + 2 cluster took 305 s to "no VM and no volume" against 144 s with the node
// driver: the volumes of a machine were deleted in a later reconcile than its VM, and every
// reconcile of a control plane machine asked the workload cluster for its etcd members first,
// also when that cluster was already gone, with no bound, on the controller's one worker.
var _ = Describe("HarvesterMachine deletion", func() {
	const (
		targetNS    = "tenant-ns"
		machineName = "c1-cp-abcde"
	)

	var (
		etcdCalls     int
		etcdDeadline  time.Duration
		etcdTimeout   time.Duration
		originalEtcd  = removeEtcdMember
		deletingSince = metav1.NewTime(time.Now().Add(-time.Minute))
	)

	BeforeEach(func() {
		etcdCalls, etcdDeadline, etcdTimeout = 0, 0, 0
		removeEtcdMember = func(ctx context.Context, _ logr.Logger, cfg *rest.Config, _ string) {
			etcdCalls++
			etcdTimeout = cfg.Timeout

			if deadline, ok := ctx.Deadline(); ok {
				etcdDeadline = time.Until(deadline)
			}
		}
	})

	AfterEach(func() { removeEtcdMember = originalEtcd })

	newVM := func(deleting bool) *kubevirtv1.VirtualMachine {
		vm := &kubevirtv1.VirtualMachine{
			ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: targetNS},
			Spec: kubevirtv1.VirtualMachineSpec{Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
				Spec: kubevirtv1.VirtualMachineInstanceSpec{Volumes: []kubevirtv1.Volume{
					{Name: "disk-0", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: machineName + "-disk-0-qbu7t"},
					}}},
					{Name: "disk-1", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: machineName + "-disk-1-zho7z"},
					}}},
					{Name: "shared", VolumeSource: kubevirtv1.VolumeSource{PersistentVolumeClaim: &kubevirtv1.PersistentVolumeClaimVolumeSource{
						PersistentVolumeClaimVolumeSource: corev1.PersistentVolumeClaimVolumeSource{ClaimName: "a-volume-of-the-user"},
					}}},
					{Name: "cloudinit", VolumeSource: kubevirtv1.VolumeSource{CloudInitNoCloud: &kubevirtv1.CloudInitNoCloudSource{}}},
				}},
			}},
		}
		if deleting {
			vm.DeletionTimestamp = &deletingSince
			vm.Finalizers = []string{"harvesterhci.io/VMController.UnsetOwnerOfPVCs"}
		}

		return vm
	}

	newScope := func(hv *hvfake.Clientset, controlPlane, clusterDeleting bool) (*HarvesterMachineReconciler, Scope) {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(infrav1.AddToScheme(scheme)).To(Succeed())
		Expect(clusterv1.AddToScheme(scheme)).To(Succeed())

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "c1-kubeconfig", Namespace: "capi-ns"},
			Data:       map[string][]byte{"value": []byte(deleteTestKubeconfig)},
		}).Build()

		cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "capi-ns"}}
		if clusterDeleting {
			cluster.DeletionTimestamp = &deletingSince
		}

		hvMachine := &infrav1.HarvesterMachine{ObjectMeta: metav1.ObjectMeta{
			Name: machineName, Namespace: "capi-ns", Finalizers: []string{infrav1.MachineFinalizer}, DeletionTimestamp: &deletingSince,
			Labels: map[string]string{},
		}}
		if controlPlane {
			hvMachine.Labels[clusterv1.MachineControlPlaneLabel] = ""
		}

		logger := log.FromContext(context.TODO())

		return &HarvesterMachineReconciler{Client: fakeClient, Scheme: scheme}, Scope{
			Ctx:              context.TODO(),
			Cluster:          cluster,
			Machine:          &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: "capi-ns"}},
			HarvesterCluster: &infrav1.HarvesterCluster{ObjectMeta: metav1.ObjectMeta{Name: "c1", Namespace: "capi-ns"}, Spec: infrav1.HarvesterClusterSpec{TargetNamespace: targetNS}},
			HarvesterMachine: hvMachine,
			HarvesterClient:  hv,
			ReconcilerClient: fakeClient,
			Logger:           &logger,
		}
	}

	vmActions := func(hv *hvfake.Clientset) []string {
		var verbs []string

		for _, action := range hv.Actions() {
			if action.GetResource().Resource == "virtualmachines" && action.GetVerb() != "get" {
				verbs = append(verbs, action.GetVerb())
			}
		}

		return verbs
	}

	It("names the volumes for Harvester to delete with the VM, and only its own", func() {
		hv := hvfake.NewSimpleClientset(newVM(false))
		var annotationAtDelete string
		hv.PrependReactor("delete", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) {
			vm, err := hv.Tracker().Get(kubevirtv1.GroupVersion.WithResource("virtualmachines"), targetNS, machineName)
			Expect(err).ToNot(HaveOccurred())
			annotationAtDelete = vm.(*kubevirtv1.VirtualMachine).Annotations[vmAnnotationRemovedPVCs]

			return false, nil, nil
		})
		r, scope := newScope(hv, false, false)

		result, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueDelay))
		Expect(vmActions(hv)).To(Equal([]string{"patch", "delete"}))
		Expect(annotationAtDelete).To(Equal(machineName + "-disk-0-qbu7t," + machineName + "-disk-1-zho7z"))
		Expect(scope.HarvesterMachine.Finalizers).To(ContainElement(infrav1.MachineFinalizer), "the machine stays until the VM has gone")
		Expect(etcdCalls).To(BeZero(), "a worker machine has no etcd member")
	})

	It("still deletes the VM when the identity may not patch it", func() {
		hv := hvfake.NewSimpleClientset(newVM(false))
		hv.PrependReactor(forbid("patch", "virtualmachines"))
		r, scope := newScope(hv, false, false)

		result, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueDelay))

		_, err = hv.KubevirtV1().VirtualMachines(targetNS).Get(context.TODO(), machineName, metav1.GetOptions{})
		Expect(err).To(HaveOccurred(), "the VM is deleted")
	})

	It("removes the etcd member of a control plane machine once, with a bound, when the cluster stays", func() {
		hv := hvfake.NewSimpleClientset(newVM(false))
		r, scope := newScope(hv, true, false)

		_, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(etcdCalls).To(Equal(1))
		Expect(etcdDeadline).To(And(BeNumerically(">", 0), BeNumerically("<=", etcdMemberRemovalTimeout)))
		Expect(etcdTimeout).To(Equal(etcdMemberRemovalTimeout))
	})

	It("does not ask the workload cluster for etcd members when the whole cluster is being deleted", func() {
		hv := hvfake.NewSimpleClientset(newVM(false))
		r, scope := newScope(hv, true, true)

		result, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueDelay))
		Expect(etcdCalls).To(BeZero())
		Expect(vmActions(hv)).To(Equal([]string{"patch", "delete"}))
	})

	It("only waits while the VM is being deleted: nothing is asked again", func() {
		hv := hvfake.NewSimpleClientset(newVM(true))
		r, scope := newScope(hv, true, false)

		result, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(deleteRequeueDelay))
		Expect(etcdCalls).To(BeZero(), "the member was dealt with before the deletion was requested")
		Expect(vmActions(hv)).To(BeEmpty())
		Expect(scope.HarvesterMachine.Finalizers).To(ContainElement(infrav1.MachineFinalizer))
	})

	It("ends when the VM has gone, and deletes volumes Harvester left behind, as before", func() {
		hv := hvfake.NewSimpleClientset(
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: machineName + "-disk-0-qbu7t", Namespace: targetNS}},
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "c1-cp-other-disk-0-aaaaa", Namespace: targetNS}},
		)
		r, scope := newScope(hv, true, true)

		result, err := r.ReconcileDelete(scope)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
		Expect(scope.HarvesterMachine.Finalizers).To(BeEmpty())
		Expect(etcdCalls).To(BeZero())

		left, err := hv.CoreV1().PersistentVolumeClaims(targetNS).List(context.TODO(), metav1.ListOptions{})
		Expect(err).ToNot(HaveOccurred())
		Expect(left.Items).To(HaveLen(1))
		Expect(left.Items[0].Name).To(Equal("c1-cp-other-disk-0-aaaaa"))
	})
})
