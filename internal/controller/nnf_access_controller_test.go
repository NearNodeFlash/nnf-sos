/*
 * Copyright 2021-2026 Hewlett Packard Enterprise Development LP
 * Other additional copyright holders may be indicated within.
 *
 * The entirety of this work is licensed under the Apache License,
 * Version 2.0 (the "License"); you may not use this file except
 * in compliance with the License.
 *
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"context"
	"os"
	"path"
	"reflect"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "github.com/onsi/gomega/gstruct"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dwsv1alpha7 "github.com/DataWorkflowServices/dws/api/v1alpha7"
	nnfv1alpha11 "github.com/NearNodeFlash/nnf-sos/api/v1alpha11"
)

const (
	accessTestUserID  uint32 = 1051
	accessTestGroupID uint32 = 1052

	// The suite's DWS ClientMount reconciler only acts on namespaces that start with "compute".
	accessTestAttachedCompute = "compute-nnf-access-test-attached"
	accessTestExternalCompute = "compute-nnf-access-test-external"

	// In no list in the SystemConfiguration. Its ClientMount is never claimed either, so the mount
	// is still waiting when the error has to be reported.
	accessTestUnlistedCompute = "unlisted-nnf-access-test"

	// In no list either, but its ClientMount is claimed, so the mount finishes.
	accessTestUnlistedClaimedCompute = "compute-nnf-access-test-unlisted"

	// In no list and without a namespace, which is how a compute nobody listed normally looks.
	accessTestNoNamespaceCompute = "nonamespace-nnf-access-test"

	// No reconciler in the suite acts on these namespaces, so their ClientMounts are never claimed.
	accessTestUnclaimedCompute1 = "unclaimed-nnf-access-test-1"
	accessTestUnclaimedCompute2 = "unclaimed-nnf-access-test-2"
)

var _ = Describe("Access Controller Test", func() {

	nodeNames := []string{
		"rabbit-nnf-access-test-node-1",
		"rabbit-nnf-access-test-node-2"}

	nnfNodes := [2]*nnfv1alpha11.NnfNode{}
	nodes := [2]*corev1.Node{}

	var systemConfiguration *dwsv1alpha7.SystemConfiguration
	var storageProfile *nnfv1alpha11.NnfStorageProfile
	var setup sync.Once

	BeforeEach(func() {
		setup.Do(func() {
			for _, nodeName := range append([]string{accessTestUnlistedCompute, accessTestUnlistedClaimedCompute}, nodeNames...) {
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
				Expect(k8sClient.Create(context.TODO(), ns)).To(Succeed(), "Create Namespace")
			}
		})

		systemConfiguration = &dwsv1alpha7.SystemConfiguration{
			TypeMeta: metav1.TypeMeta{},
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default",
				Namespace: corev1.NamespaceDefault,
			},
			Spec: dwsv1alpha7.SystemConfigurationSpec{
				ExternalComputeNodes: []dwsv1alpha7.SystemConfigurationExternalComputeNode{
					{Name: accessTestExternalCompute},
				},
				StorageNodes: []dwsv1alpha7.SystemConfigurationStorageNode{
					{
						Type: "Rabbit",
						Name: "rabbit-nnf-access-test-node-1",
						ComputesAccess: []dwsv1alpha7.SystemConfigurationComputeNodeReference{
							{Name: accessTestAttachedCompute, Index: 0},
						},
					},
					{
						Type: "Rabbit",
						Name: "rabbit-nnf-access-test-node-2",
						ComputesAccess: []dwsv1alpha7.SystemConfigurationComputeNodeReference{
							{Name: accessTestUnclaimedCompute1, Index: 0},
							{Name: accessTestUnclaimedCompute2, Index: 1},
						},
					},
				},
			},
		}

		for i, nodeName := range nodeNames {
			// Create the node - set it to up as ready
			nodes[i] = &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: nodeName,
					Labels: map[string]string{
						nnfv1alpha11.RabbitNodeSelectorLabel: "true",
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Status: corev1.ConditionTrue,
							Type:   corev1.NodeReady,
						},
					},
				},
			}

			Expect(k8sClient.Create(context.TODO(), nodes[i])).To(Succeed())

			nnfNodes[i] = &nnfv1alpha11.NnfNode{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nnf-nlc",
					Namespace: nodeName,
				},
				Spec: nnfv1alpha11.NnfNodeSpec{
					State: nnfv1alpha11.ResourceEnable,
				},
			}
			Expect(k8sClient.Create(context.TODO(), nnfNodes[i])).To(Succeed())

			Eventually(func(g Gomega) error {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(nnfNodes[i]), nnfNodes[i])).To(Succeed())
				nnfNodes[i].Status.LNetNid = "1.2.3.4@tcp0"
				return k8sClient.Update(context.TODO(), nnfNodes[i])
			}).Should(Succeed(), "set LNet Nid in NnfNode")

			storage := &dwsv1alpha7.Storage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: corev1.NamespaceDefault,
				},
			}

			Eventually(func() error { // wait until the SystemConfiguration controller creates the storage
				return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storage), storage)
			}).ShouldNot(Succeed())
		}

		Expect(k8sClient.Create(context.TODO(), systemConfiguration)).To(Succeed())

		// Create a pinned NnfStorageProfile for the unit tests.
		storageProfile = createBasicPinnedNnfStorageProfile()
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(context.TODO(), storageProfile)).To(Succeed())
		profExpected := &nnfv1alpha11.NnfStorageProfile{}
		Eventually(func() error { // Delete can still return the cached object. Wait until the object is no longer present
			return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storageProfile), profExpected)
		}).ShouldNot(Succeed())

		for i := range nodeNames {
			Expect(k8sClient.Delete(context.TODO(), nnfNodes[i])).To(Succeed())
			tempNnfNode := &nnfv1alpha11.NnfNode{}
			Eventually(func() error { // Delete can still return the cached object. Wait until the object is no longer present
				return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(nnfNodes[i]), tempNnfNode)
			}).ShouldNot(Succeed())

			Expect(k8sClient.Delete(context.TODO(), nodes[i])).To(Succeed())
			tempNode := &corev1.Node{}
			Eventually(func() error { // Delete can still return the cached object. Wait until the object is no longer present
				return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(nodes[i]), tempNode)
			}).ShouldNot(Succeed())
		}

		Expect(k8sClient.Delete(context.TODO(), systemConfiguration)).To(Succeed())
		tempConfig := &dwsv1alpha7.SystemConfiguration{}
		Eventually(func() error { // Delete can still return the cached object. Wait until the object is no longer present
			return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(systemConfiguration), tempConfig)
		}).ShouldNot(Succeed())
	})

	Describe("Create Client Mounts", func() {

		It("Creates Lustre Client Mount", func() {
			allocationNodes := make([]nnfv1alpha11.NnfStorageAllocationNodes, len(nodeNames))
			for idx, nodeName := range nodeNames {
				allocationNodes[idx] = nnfv1alpha11.NnfStorageAllocationNodes{
					Count: 1,
					Name:  nodeName,
				}
			}

			storage := &nnfv1alpha11.NnfStorage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nnf-access-test-storage-lustre",
					Namespace: corev1.NamespaceDefault,
				},
				Spec: nnfv1alpha11.NnfStorageSpec{
					FileSystemType: "lustre",
					AllocationSets: []nnfv1alpha11.NnfStorageAllocationSetSpec{
						{
							Name:     "mgtmdt",
							Capacity: 50000000000,
							NnfStorageLustreSpec: nnfv1alpha11.NnfStorageLustreSpec{
								TargetType: "mgtmdt",
							},
							Nodes: []nnfv1alpha11.NnfStorageAllocationNodes{
								{
									Count: 1,
									Name:  nodeNames[0],
								},
							},
						},
						{
							Name:     "ost",
							Capacity: 50000000000,
							NnfStorageLustreSpec: nnfv1alpha11.NnfStorageLustreSpec{
								TargetType: "ost",
							},
							Nodes: allocationNodes,
						},
					},
				},
			}

			verifyClientMount(storage, storageProfile, nodeNames)
		})

		It("Creates XFS Client Mount", func() {

			storage := &nnfv1alpha11.NnfStorage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nnf-access-test-storage-xfs",
					Namespace: corev1.NamespaceDefault,
				},
				Spec: nnfv1alpha11.NnfStorageSpec{
					FileSystemType: "xfs",
					AllocationSets: []nnfv1alpha11.NnfStorageAllocationSetSpec{
						{
							Name:     "xfs",
							Capacity: 50000000000,
							Nodes: []nnfv1alpha11.NnfStorageAllocationNodes{
								{
									Count: 1,
									Name:  nodeNames[0],
								},
								{
									Count: 1,
									Name:  nodeNames[1],
								},
							},
						},
					},
				},
			}

			verifyClientMount(storage, storageProfile, nodeNames)
		})

		It("Creates GFS2 Client Mount", func() {

			storage := &nnfv1alpha11.NnfStorage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nnf-access-test-storage-gfs2",
					Namespace: corev1.NamespaceDefault,
				},
				Spec: nnfv1alpha11.NnfStorageSpec{
					FileSystemType: "gfs2",
					AllocationSets: []nnfv1alpha11.NnfStorageAllocationSetSpec{
						{
							Name:     "gfs2",
							Capacity: 50000000000,
							Nodes: []nnfv1alpha11.NnfStorageAllocationNodes{
								{
									Count: 1,
									Name:  nodeNames[0],
								},
								{
									Count: 1,
									Name:  nodeNames[1],
								},
							},
						},
					},
				},
			}

			verifyClientMount(storage, storageProfile, nodeNames)
		})

		It("Creates Raw Client Mount", func() {

			storage := &nnfv1alpha11.NnfStorage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nnf-access-test-storage-raw",
					Namespace: corev1.NamespaceDefault,
				},
				Spec: nnfv1alpha11.NnfStorageSpec{
					FileSystemType: "raw",
					AllocationSets: []nnfv1alpha11.NnfStorageAllocationSetSpec{
						{
							Name:     "raw",
							Capacity: 50000000000,
							Nodes: []nnfv1alpha11.NnfStorageAllocationNodes{
								{
									Count: 1,
									Name:  nodeNames[0],
								},
								{
									Count: 1,
									Name:  nodeNames[1],
								},
							},
						},
					},
				},
			}

			verifyClientMount(storage, storageProfile, nodeNames)
		})
	})

	Describe("Compute access", func() {

		It("Mounts and unmounts Lustre on an external compute", func() {
			storage := lustreStorageForAccessTest("nnf-access-test-storage-lustre-external", nodeNames)
			computes := createStorageAndComputes(storage, []string{accessTestAttachedCompute, accessTestExternalCompute})
			access := createComputeAccess(storage, storageProfile, computes)
			defer deleteComputeAccess(access, computes, storage)

			By("Verify NNF Access goes Ready in mounted state")
			Eventually(func(g Gomega) bool {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				return access.Status.Ready && access.Status.State == "mounted"
			}).Should(BeTrue())

			By("Set NNF Access Desired State to unmounted")
			Eventually(func(g Gomega) error {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				access.Spec.DesiredState = "unmounted"
				return k8sClient.Update(context.TODO(), access)
			}).Should(Succeed())

			By("Verify NNF Access goes Ready in unmounted state")
			Eventually(func(g Gomega) bool {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				return access.Status.Ready && access.Status.State == "unmounted"
			}).Should(BeTrue())
		})

		It("Names every compute whose ClientMount is never claimed", func() {
			storage := lustreStorageForAccessTest("nnf-access-test-storage-lustre-unclaimed", nodeNames)
			computes := createStorageAndComputes(storage, []string{accessTestUnclaimedCompute1, accessTestUnclaimedCompute2})

			// Set after the NnfStorage exists: the NnfStorage controller reads the same variable.
			DeferCleanup(os.Setenv, "NNF_CHILD_RESOURCE_TIMEOUT_SECONDS", os.Getenv("NNF_CHILD_RESOURCE_TIMEOUT_SECONDS"))
			Expect(os.Setenv("NNF_CHILD_RESOURCE_TIMEOUT_SECONDS", "0")).To(Succeed())

			access := createComputeAccess(storage, storageProfile, computes)
			defer deleteComputeAccess(access, computes, storage)

			Eventually(func(g Gomega) string {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				g.Expect(access.Status.Error).ToNot(BeNil())
				return access.Status.Error.DebugMessage
			}).Should(ContainSubstring("Nodes: unclaimed-nnf-access-test-[1-2] (2): ClientMount has not been reconciled after 0 seconds"))
		})

		It("Reports a compute that SystemConfiguration does not list", func() {
			storage := lustreStorageForAccessTest("nnf-access-test-storage-lustre-unlisted", nodeNames)
			computes := createStorageAndComputes(storage, []string{accessTestAttachedCompute, accessTestUnlistedCompute})
			access := createComputeAccess(storage, storageProfile, computes)
			defer deleteComputeAccess(access, computes, storage)

			Eventually(func(g Gomega) string {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				g.Expect(access.Status.Error).ToNot(BeNil())
				g.Expect(access.Status.Error.UserMessage).To(ContainSubstring(accessTestUnlistedCompute))
				g.Expect(access.Status.Error.Severity).To(Equal(dwsv1alpha7.SeverityMajor))
				g.Expect(access.Status.Ready).To(BeFalse())
				return access.Status.Error.DebugMessage
			}).Should(ContainSubstring("Node: " + accessTestUnlistedCompute + ": compute is not listed in SystemConfiguration"))
		})

		It("Reports an unlisted compute that has no namespace", func() {
			storage := lustreStorageForAccessTest("nnf-access-test-storage-lustre-nonamespace", nodeNames)
			computes := createStorageAndComputes(storage, []string{accessTestAttachedCompute})
			addCompute(computes, accessTestNoNamespaceCompute)
			access := createComputeAccess(storage, storageProfile, computes)
			defer deleteComputeAccess(access, computes, storage)

			reportsUnlisted := func(g Gomega) {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				g.Expect(access.Status.Error).ToNot(BeNil())
				g.Expect(access.Status.Error.UserMessage).To(ContainSubstring("Node: " + accessTestNoNamespaceCompute + ": compute is not listed in SystemConfiguration"))
				g.Expect(access.Status.Error.Severity).To(Equal(dwsv1alpha7.SeverityMajor))
				g.Expect(access.Status.Ready).To(BeFalse())
			}
			Eventually(reportsUnlisted).Should(Succeed())

			// Creating its ClientMount fails on every pass, and that failure must not replace the report.
			Consistently(reportsUnlisted, "3s", "100ms").Should(Succeed())
		})

		It("Stops reporting Ready when an unlisted compute is added", func() {
			storage := lustreStorageForAccessTest("nnf-access-test-storage-lustre-added", nodeNames)
			computes := createStorageAndComputes(storage, []string{accessTestAttachedCompute})
			shareOwner(computes, storage.Name)
			access := createComputeAccess(storage, storageProfile, computes)
			shareOwner(access, storage.Name)
			defer deleteComputeAccess(access, computes, storage)

			Eventually(func(g Gomega) bool {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				return access.Status.Ready && access.Status.State == "mounted"
			}).Should(BeTrue())

			addCompute(computes, accessTestUnlistedClaimedCompute)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
				g.Expect(access.Status.Error).ToNot(BeNil())
				g.Expect(access.Status.Error.UserMessage).To(ContainSubstring(accessTestUnlistedClaimedCompute))
				g.Expect(access.Status.Ready).To(BeFalse())
			}).Should(Succeed())
		})
	})
})

// addCompute adds a compute to a Computes resource that already exists.
func addCompute(computes *dwsv1alpha7.Computes, computeName string) {
	Eventually(func(g Gomega) error {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(computes), computes)).To(Succeed())
		computes.Data = append(computes.Data, dwsv1alpha7.ComputesData{Name: computeName})
		return k8sClient.Update(context.TODO(), computes)
	}).Should(Succeed(), "add compute")
}

// shareOwner sets the owner labels that lead a Computes change to its NnfAccess.
func shareOwner(object client.Object, ownerName string) {
	Eventually(func(g Gomega) error {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(object), object)).To(Succeed())
		labels := object.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[dwsv1alpha7.OwnerKindLabel] = "Workflow"
		labels[dwsv1alpha7.OwnerNameLabel] = ownerName
		labels[dwsv1alpha7.OwnerNamespaceLabel] = corev1.NamespaceDefault
		object.SetLabels(labels)
		return k8sClient.Update(context.TODO(), object)
	}).Should(Succeed(), "set owner labels")
}

func lustreStorageForAccessTest(name string, nodeNames []string) *nnfv1alpha11.NnfStorage {
	allocationNodes := make([]nnfv1alpha11.NnfStorageAllocationNodes, len(nodeNames))
	for idx, nodeName := range nodeNames {
		allocationNodes[idx] = nnfv1alpha11.NnfStorageAllocationNodes{Count: 1, Name: nodeName}
	}

	return &nnfv1alpha11.NnfStorage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: corev1.NamespaceDefault,
		},
		Spec: nnfv1alpha11.NnfStorageSpec{
			FileSystemType: "lustre",
			AllocationSets: []nnfv1alpha11.NnfStorageAllocationSetSpec{
				{
					Name:     "mgtmdt",
					Capacity: 50000000000,
					NnfStorageLustreSpec: nnfv1alpha11.NnfStorageLustreSpec{
						TargetType: "mgtmdt",
					},
					Nodes: allocationNodes[:1],
				},
				{
					Name:     "ost",
					Capacity: 50000000000,
					NnfStorageLustreSpec: nnfv1alpha11.NnfStorageLustreSpec{
						TargetType: "ost",
					},
					Nodes: allocationNodes,
				},
			},
		},
	}
}

// createStorageAndComputes creates the storage and a Computes resource that names computeNames.
func createStorageAndComputes(storage *nnfv1alpha11.NnfStorage, computeNames []string) *dwsv1alpha7.Computes {
	Expect(k8sClient.Create(context.TODO(), storage)).To(Succeed(), "Create NNF Storage")
	Eventually(func(g Gomega) error {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storage), storage)).To(Succeed())
		storage.Status.MgsAddress = "127.0.0.1@tcp"
		return k8sClient.Status().Update(context.TODO(), storage)
	}).Should(Succeed())

	// Let the NnfStorage controller finish creating its children, so a short spec does not delete
	// the storage in the middle of that.
	childCount := 0
	for _, allocationSet := range storage.Spec.AllocationSets {
		childCount += len(allocationSet.Nodes)
	}
	Eventually(func(g Gomega) int {
		nnfNodeStorages := &nnfv1alpha11.NnfNodeStorageList{}
		g.Expect(k8sClient.List(context.TODO(), nnfNodeStorages, dwsv1alpha7.MatchingOwner(storage))).To(Succeed())
		return len(nnfNodeStorages.Items)
	}).Should(Equal(childCount))

	computes := &dwsv1alpha7.Computes{
		ObjectMeta: metav1.ObjectMeta{
			Name:      storage.Name,
			Namespace: corev1.NamespaceDefault,
		},
	}
	for _, computeName := range computeNames {
		computes.Data = append(computes.Data, dwsv1alpha7.ComputesData{Name: computeName})

		// The SystemConfiguration controller creates a namespace for each compute it lists.
		Eventually(func() error {
			return k8sClient.Get(context.TODO(), client.ObjectKey{Name: computeName}, &corev1.Namespace{})
		}).Should(Succeed(), "compute namespace exists")
	}
	Expect(k8sClient.Create(context.TODO(), computes)).To(Succeed(), "Create Computes")

	return computes
}

// createComputeAccess creates a mounted NnfAccess for the computes.
func createComputeAccess(storage *nnfv1alpha11.NnfStorage, storageProfile *nnfv1alpha11.NnfStorageProfile, computes *dwsv1alpha7.Computes) *nnfv1alpha11.NnfAccess {
	access := &nnfv1alpha11.NnfAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:      storage.Name,
			Namespace: corev1.NamespaceDefault,
		},
		Spec: nnfv1alpha11.NnfAccessSpec{
			DesiredState:     "mounted",
			TeardownState:    dwsv1alpha7.StatePreRun,
			Target:           "single",
			MakeClientMounts: true,
			MountPath:        "/mnt/nnf/12345-0/",
			UserID:           accessTestUserID,
			GroupID:          accessTestGroupID,
			ClientReference: corev1.ObjectReference{
				Kind:      reflect.TypeOf(dwsv1alpha7.Computes{}).Name(),
				Name:      computes.Name,
				Namespace: computes.Namespace,
			},
			StorageReference: corev1.ObjectReference{
				Kind:      reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name(),
				Name:      storage.Name,
				Namespace: storage.Namespace,
			},
		},
	}

	addPinnedStorageProfileLabel(access, storageProfile)

	Expect(k8sClient.Create(context.TODO(), access)).To(Succeed(), "Create NNF Access")

	return access
}

func deleteComputeAccess(access *nnfv1alpha11.NnfAccess, computes *dwsv1alpha7.Computes, storage *nnfv1alpha11.NnfStorage) {
	By("Deleting the NNF Access")
	Expect(k8sClient.Delete(context.TODO(), access)).To(Succeed())
	Eventually(func() error {
		return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)
	}).ShouldNot(Succeed())

	Expect(k8sClient.Delete(context.TODO(), computes)).To(Succeed())

	By("Deleting the NNF Storage")
	Expect(k8sClient.Delete(context.TODO(), storage)).To(Succeed())
	Eventually(func() error {
		return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storage), storage)
	}).ShouldNot(Succeed())
}

func verifyClientMount(storage *nnfv1alpha11.NnfStorage, storageProfile *nnfv1alpha11.NnfStorageProfile, nodeNames []string) {
	Expect(k8sClient.Create(context.TODO(), storage)).To(Succeed(), "Create NNF Storage")
	Eventually(func(g Gomega) error {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storage), storage)).To(Succeed())
		storage.Status.MgsAddress = "127.0.0.1@tcp"
		return k8sClient.Status().Update(context.TODO(), storage)
	}).Should(Succeed())

	mountPath := "/mnt/nnf/12345-0/"
	access := &nnfv1alpha11.NnfAccess{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "nnf-access-test-access-" + storage.Spec.FileSystemType,
			Namespace: corev1.NamespaceDefault,
		},
		Spec: nnfv1alpha11.NnfAccessSpec{

			DesiredState:     "mounted",
			TeardownState:    dwsv1alpha7.StatePreRun,
			Target:           "all",
			ClientReference:  corev1.ObjectReference{},
			MakeClientMounts: true,
			MountPath:        mountPath,
			MountPathPrefix:  mountPath,
			UserID:           accessTestUserID,
			GroupID:          accessTestGroupID,

			StorageReference: corev1.ObjectReference{
				Kind:      reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name(),
				Name:      storage.Name,
				Namespace: storage.Namespace,
			},
		},
	}

	addPinnedStorageProfileLabel(access, storageProfile)

	Expect(k8sClient.Create(context.TODO(), access)).To(Succeed(), "Create NNF Access")

	By("Verify NNF Access goes Ready in mounted state")
	Eventually(func(g Gomega) bool {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
		return access.Status.Ready && access.Status.State == "mounted"
	}).Should(BeTrue())

	By("Verify Client Mounts")
	for _, nodeName := range nodeNames {
		mount := &dwsv1alpha7.ClientMount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clientMountName(access),
				Namespace: nodeName,
			},
		}
		Eventually(func(g Gomega) bool {
			g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(mount), mount)).To(Succeed())
			g.Expect(mount.Status.Mounts).ToNot(HaveLen(0))

			for _, mountStatus := range mount.Status.Mounts {
				if mountStatus.Ready == false {
					return false
				}
			}
			return true
		}).Should(BeTrue())

		Expect(mount.Spec).To(MatchFields(IgnoreExtras, Fields{
			"Node":         Equal(nodeName),
			"DesiredState": Equal(dwsv1alpha7.ClientMountStateMounted),
			"Mounts":       HaveLen(1),
		}))

		Expect(mount.Status.Error).To(BeNil())
		Expect(mount.Status.Mounts).To(HaveLen(1))
		Expect(mount.Status.Mounts[0]).To(MatchAllFields(Fields{
			"State": Equal(dwsv1alpha7.ClientMountStateMounted),
			"Ready": BeTrue(),
		}))

		// If not lustre, verify the index mount directory
		if storage.Spec.FileSystemType != "lustre" {
			p := path.Join(mountPath, nodeName+"-0")
			Expect(mount.Spec.Mounts[0].MountPath).To(Equal(p))
		}

		// The user and group IDs are used for the $USERID and $GROUPID command variables,
		// so they must be present for every file system type and not just the ones that
		// set permissions.
		Expect(mount.Spec.Mounts[0].UserID).To(Equal(accessTestUserID))
		Expect(mount.Spec.Mounts[0].GroupID).To(Equal(accessTestGroupID))

		// SetPermissions is what makes the ClientMount reconciler chown the mount path, so it
		// must stay off for the file system types that only want the IDs for command variables.
		Expect(mount.Spec.Mounts[0].SetPermissions).To(Equal(storage.Spec.FileSystemType == "raw"))
	}

	By("Set NNF Access Desired State to unmounted")
	Eventually(func(g Gomega) error {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
		access.Spec.DesiredState = "unmounted"
		return k8sClient.Update(context.TODO(), access)
	}).Should(Succeed())

	By("Verify NNF Access goes Ready in unmounted state")
	Eventually(func(g Gomega) bool {
		g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)).To(Succeed())
		return access.Status.Ready && access.Status.State == "unmounted"
	}).Should(BeTrue())

	By("Verify Client Mounts go unmounted")
	for _, nodeName := range nodeNames {
		mount := &dwsv1alpha7.ClientMount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clientMountName(access),
				Namespace: nodeName,
			},
		}
		Eventually(func(g Gomega) bool {
			g.Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(mount), mount)).To(Succeed())
			g.Expect(mount.Status.Mounts).ToNot(HaveLen(0))

			for _, mountStatus := range mount.Status.Mounts {
				if mountStatus.Ready == false {
					return false
				}
			}
			return true
		}).Should(BeTrue())

		Expect(mount.Spec).To(MatchFields(IgnoreExtras, Fields{
			"Node":         Equal(nodeName),
			"DesiredState": Equal(dwsv1alpha7.ClientMountStateUnmounted),
			"Mounts":       HaveLen(1),
		}))
		Expect(mount.Status.Error).To(BeNil())
		Expect(mount.Status.Mounts).To(HaveLen(1))
		Expect(mount.Status.Mounts[0]).To(MatchAllFields(Fields{
			"State": Equal(dwsv1alpha7.ClientMountStateUnmounted),
			"Ready": BeTrue(),
		}))
	}

	By("Deleting the NNF Access")
	Expect(k8sClient.Delete(context.TODO(), access)).To(Succeed())

	Eventually(func() error {
		return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(access), access)
	}).ShouldNot(Succeed())

	By("Deleting the NNF Storage")
	Expect(k8sClient.Delete(context.TODO(), storage)).To(Succeed())

	Eventually(func() error {
		return k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(storage), storage)
	}).ShouldNot(Succeed())
}
