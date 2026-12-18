/*
 * Copyright 2026 Hewlett Packard Enterprise Development LP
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
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dwsv1alpha7 "github.com/DataWorkflowServices/dws/api/v1alpha7"
	nnfv1alpha11 "github.com/NearNodeFlash/nnf-sos/api/v1alpha11"
)

// accessStubClient serves fixed objects, answers NotFound for anything else, and counts Gets by kind.
type accessStubClient struct {
	client.Client
	systemConfiguration *dwsv1alpha7.SystemConfiguration
	storages            map[string]*dwsv1alpha7.Storage
	systemStatus        *dwsv1alpha7.SystemStatus
	clientMounts        []dwsv1alpha7.ClientMount
	gets                map[string]int
}

func (c *accessStubClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "stub"}, key.Name)
	switch o := obj.(type) {
	case *dwsv1alpha7.SystemConfiguration:
		c.gets["SystemConfiguration"]++
		if c.systemConfiguration == nil {
			return notFound
		}
		c.systemConfiguration.DeepCopyInto(o)
		return nil
	case *dwsv1alpha7.Storage:
		c.gets["Storage"]++
		storage, found := c.storages[key.Name]
		if !found {
			return notFound
		}
		storage.DeepCopyInto(o)
		return nil
	case *dwsv1alpha7.SystemStatus:
		c.gets["SystemStatus"]++
		if c.systemStatus == nil {
			return notFound
		}
		c.systemStatus.DeepCopyInto(o)
		return nil
	}
	return notFound
}

func (c *accessStubClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if l, ok := list.(*dwsv1alpha7.ClientMountList); ok {
		l.Items = append(l.Items, c.clientMounts...)
	}
	return nil
}

// newAccessStub describes rabbit-1 with compute-1 and compute-2, rabbit-2 with compute-3, and external-1.
func newAccessStub() *accessStubClient {
	return &accessStubClient{
		systemConfiguration: &dwsv1alpha7.SystemConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: corev1.NamespaceDefault},
			Spec: dwsv1alpha7.SystemConfigurationSpec{
				ExternalComputeNodes: []dwsv1alpha7.SystemConfigurationExternalComputeNode{{Name: "external-1"}},
				StorageNodes: []dwsv1alpha7.SystemConfigurationStorageNode{
					{Type: "Rabbit", Name: "rabbit-1", ComputesAccess: []dwsv1alpha7.SystemConfigurationComputeNodeReference{
						{Name: "compute-1", Index: 0}, {Name: "compute-2", Index: 1},
					}},
					{Type: "Rabbit", Name: "rabbit-2", ComputesAccess: []dwsv1alpha7.SystemConfigurationComputeNodeReference{
						{Name: "compute-3", Index: 0},
					}},
				},
			},
		},
		storages: map[string]*dwsv1alpha7.Storage{
			"rabbit-1": accessStubStorage("rabbit-1", nil),
			"rabbit-2": accessStubStorage("rabbit-2", nil),
		},
		gets: map[string]int{},
	}
}

func accessStubStorage(rabbit string, computes map[string]dwsv1alpha7.ResourceStatus) *dwsv1alpha7.Storage {
	storage := &dwsv1alpha7.Storage{ObjectMeta: metav1.ObjectMeta{Name: rabbit, Namespace: corev1.NamespaceDefault}}
	for name, status := range computes {
		storage.Status.Access.Computes = append(storage.Status.Access.Computes, dwsv1alpha7.Node{Name: name, Status: status})
	}
	return storage
}

func accessStubSystemStatus(nodes map[string]dwsv1alpha7.SystemNodeStatus) *dwsv1alpha7.SystemStatus {
	return &dwsv1alpha7.SystemStatus{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: corev1.NamespaceDefault},
		Data:       dwsv1alpha7.SystemStatusData{Nodes: nodes},
	}
}

func accessStubReconciler(stub *accessStubClient) *NnfAccessReconciler {
	return &NnfAccessReconciler{Client: stub, Log: logr.Discard()}
}

// accessStubLoggingReconciler also returns the log lines the reconciler writes.
func accessStubLoggingReconciler(stub *accessStubClient) (*NnfAccessReconciler, *[]string) {
	lines := &[]string{}
	logger := funcr.New(func(prefix, args string) { *lines = append(*lines, args) }, funcr.Options{})
	return &NnfAccessReconciler{Client: stub, Log: logger}, lines
}

// accessStubComputeAccess is a compute NnfAccess for a Lustre file system.
func accessStubComputeAccess(desiredState string) *nnfv1alpha11.NnfAccess {
	return &nnfv1alpha11.NnfAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "stub-0-computes", Namespace: corev1.NamespaceDefault},
		Spec: nnfv1alpha11.NnfAccessSpec{
			DesiredState:     desiredState,
			MakeClientMounts: true,
			ClientReference:  corev1.ObjectReference{Kind: "Computes", Name: "stub", Namespace: corev1.NamespaceDefault},
			StorageReference: corev1.ObjectReference{Kind: "NnfStorage", Name: "stub-0", Namespace: corev1.NamespaceDefault},
		},
		Status: nnfv1alpha11.NnfAccessStatus{State: desiredState},
	}
}

// accessStubLustreClientMount references the NnfStorage, as mapClientNetworkStorage builds it.
func accessStubLustreClientMount(access *nnfv1alpha11.NnfAccess, node string) dwsv1alpha7.ClientMount {
	return dwsv1alpha7.ClientMount{
		ObjectMeta: metav1.ObjectMeta{Name: clientMountName(access), Namespace: node},
		Spec: dwsv1alpha7.ClientMountSpec{
			Node:         node,
			DesiredState: dwsv1alpha7.ClientMountState(access.Spec.DesiredState),
			Mounts: []dwsv1alpha7.ClientMountInfo{{
				Type: "lustre",
				Device: dwsv1alpha7.ClientMountDevice{
					Type:            dwsv1alpha7.ClientMountDeviceTypeLustre,
					DeviceReference: &dwsv1alpha7.ClientMountDeviceReference{ObjectReference: access.Spec.StorageReference},
				},
			}},
		},
	}
}

// accessStubLocalClientMount references an NnfNodeStorage on the Rabbit, as mapClientLocalStorage builds it.
func accessStubLocalClientMount(access *nnfv1alpha11.NnfAccess, node string, rabbit string) dwsv1alpha7.ClientMount {
	clientMount := accessStubLustreClientMount(access, node)
	clientMount.Spec.Mounts[0].Type = "xfs"
	clientMount.Spec.Mounts[0].Device.Type = dwsv1alpha7.ClientMountDeviceTypeLVM
	clientMount.Spec.Mounts[0].Device.DeviceReference.ObjectReference = corev1.ObjectReference{
		Kind: "NnfNodeStorage", Name: "stub-0", Namespace: rabbit,
	}
	return clientMount
}

// accessStubFinishedClientMount has been claimed and has reached the access's desired state.
func accessStubFinishedClientMount(access *nnfv1alpha11.NnfAccess, node string) dwsv1alpha7.ClientMount {
	clientMount := accessStubLustreClientMount(access, node)
	clientMount.Finalizers = []string{finalizerNnfClientMount}
	clientMount.Status.Mounts = []dwsv1alpha7.ClientMountInfoStatus{
		{State: dwsv1alpha7.ClientMountState(access.Spec.DesiredState), Ready: true},
	}
	return clientMount
}

func requireMajorError(t *testing.T, err error, substring string) {
	t.Helper()
	if err == nil {
		t.Fatalf("got no error, want one containing %q", substring)
	}
	if !strings.Contains(err.Error(), substring) {
		t.Fatalf("got error %q, want it to contain %q", err.Error(), substring)
	}
	info, ok := err.(*dwsv1alpha7.ResourceErrorInfo)
	if !ok {
		t.Fatalf("got error type %T, want *ResourceErrorInfo", err)
	}
	if info.Severity != dwsv1alpha7.SeverityMajor {
		t.Fatalf("got severity %q, want Major", info.Severity)
	}
}

func TestAccessSystemViewReadsEachResourceOnce(t *testing.T) {
	ctx := context.Background()
	stub := newAccessStub()
	stub.systemStatus = accessStubSystemStatus(map[string]dwsv1alpha7.SystemNodeStatus{"compute-1": dwsv1alpha7.SystemNodeStatusEnabled})
	view := newAccessSystemView(stub)

	computes := []string{"compute-1", "compute-2", "compute-3"}
	for i := 0; i < 1000; i++ {
		if _, found, err := view.rabbitForCompute(ctx, computes[i%len(computes)]); err != nil || !found {
			t.Fatalf("rabbitForCompute: found=%v err=%v", found, err)
		}
	}
	rabbits := []string{"rabbit-1", "rabbit-2"}
	for i := 0; i < 5; i++ {
		if _, err := view.storageForRabbit(ctx, rabbits[i%len(rabbits)]); err != nil {
			t.Fatalf("storageForRabbit: %v", err)
		}
		view.computeDisabled(ctx, "compute-1")
	}

	want := map[string]int{"SystemConfiguration": 1, "Storage": 2, "SystemStatus": 1}
	for kind, count := range want {
		if stub.gets[kind] != count {
			t.Errorf("%s was read %d times, want %d", kind, stub.gets[kind], count)
		}
	}
}

func TestAccessSystemViewLookups(t *testing.T) {
	ctx := context.Background()

	t.Run("compute under a Rabbit", func(t *testing.T) {
		rabbit, found, err := newAccessSystemView(newAccessStub()).rabbitForCompute(ctx, "compute-3")
		if rabbit != "rabbit-2" || !found || err != nil {
			t.Fatalf("got (%q, %v, %v), want (rabbit-2, true, nil)", rabbit, found, err)
		}
	})

	t.Run("compute under no Rabbit", func(t *testing.T) {
		rabbit, found, err := newAccessSystemView(newAccessStub()).rabbitForCompute(ctx, "ghost-1")
		if rabbit != "" || found || err != nil {
			t.Fatalf("got (%q, %v, %v), want (\"\", false, nil)", rabbit, found, err)
		}
	})

	t.Run("no SystemConfiguration", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration = nil
		_, _, err := newAccessSystemView(stub).rabbitForCompute(ctx, "compute-1")
		requireMajorError(t, err, "could not get SystemConfiguration")
	})

	t.Run("missing Storage is read once and the failure kept", func(t *testing.T) {
		stub := newAccessStub()
		delete(stub.storages, "rabbit-2")
		view := newAccessSystemView(stub)
		_, first := view.storageForRabbit(ctx, "rabbit-2")
		_, second := view.storageForRabbit(ctx, "rabbit-2")
		if first == nil || second == nil {
			t.Fatalf("got errors (%v, %v), want both non-nil", first, second)
		}
		if stub.gets["Storage"] != 1 {
			t.Fatalf("Storage was read %d times, want 1", stub.gets["Storage"])
		}
	})

	t.Run("no SystemStatus", func(t *testing.T) {
		if newAccessSystemView(newAccessStub()).computeDisabled(ctx, "compute-1") {
			t.Fatal("got disabled, want not disabled")
		}
	})

	t.Run("compute Disabled in SystemStatus", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemStatus = accessStubSystemStatus(map[string]dwsv1alpha7.SystemNodeStatus{
			"compute-1": dwsv1alpha7.SystemNodeStatusDisabled,
			"compute-2": dwsv1alpha7.SystemNodeStatusEnabled,
		})
		view := newAccessSystemView(stub)
		if !view.computeDisabled(ctx, "compute-1") || view.computeDisabled(ctx, "compute-2") {
			t.Fatal("want compute-1 disabled and compute-2 not")
		}
	})
}

func TestAccessSystemViewIsPerPass(t *testing.T) {
	ctx := context.Background()
	stub := newAccessStub()
	oldView := newAccessSystemView(stub)
	if rabbit, _, _ := oldView.rabbitForCompute(ctx, "compute-1"); rabbit != "rabbit-1" {
		t.Fatalf("got %q, want rabbit-1", rabbit)
	}

	stub.systemConfiguration.Spec.StorageNodes[0].ComputesAccess = nil
	stub.systemConfiguration.Spec.StorageNodes[1].ComputesAccess = append(stub.systemConfiguration.Spec.StorageNodes[1].ComputesAccess,
		dwsv1alpha7.SystemConfigurationComputeNodeReference{Name: "compute-1", Index: 1})

	if rabbit, _, _ := newAccessSystemView(stub).rabbitForCompute(ctx, "compute-1"); rabbit != "rabbit-2" {
		t.Fatalf("new view got %q, want rabbit-2", rabbit)
	}
	if rabbit, _, _ := oldView.rabbitForCompute(ctx, "compute-1"); rabbit != "rabbit-1" {
		t.Fatalf("old view got %q, want rabbit-1", rabbit)
	}
}

func TestAccessOfflineCheckUnchanged(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")

	check := func(stub *accessStubClient, clientMount dwsv1alpha7.ClientMount) (bool, bool, error) {
		return accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub))
	}

	cases := []struct {
		name        string
		status      dwsv1alpha7.ResourceStatus
		systemState dwsv1alpha7.SystemNodeStatus
		offline     bool
		fenced      bool
	}{
		{name: "healthy", status: dwsv1alpha7.ReadyStatus},
		{name: "fenced", status: dwsv1alpha7.FencedStatus, offline: true, fenced: true},
		{name: "offline", status: dwsv1alpha7.OfflineStatus, offline: true},
		{name: "disabled in SystemStatus", status: dwsv1alpha7.ReadyStatus, systemState: dwsv1alpha7.SystemNodeStatusDisabled, offline: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newAccessStub()
			stub.storages["rabbit-1"] = accessStubStorage("rabbit-1", map[string]dwsv1alpha7.ResourceStatus{"compute-1": tc.status})
			if tc.systemState != "" {
				stub.systemStatus = accessStubSystemStatus(map[string]dwsv1alpha7.SystemNodeStatus{"compute-1": tc.systemState})
			}
			offline, fenced, err := check(stub, accessStubLustreClientMount(access, "compute-1"))
			if offline != tc.offline || fenced != tc.fenced || err != nil {
				t.Fatalf("got (%v, %v, %v), want (%v, %v, nil)", offline, fenced, err, tc.offline, tc.fenced)
			}
		})
	}

	t.Run("compute under no Rabbit", func(t *testing.T) {
		_, _, err := check(newAccessStub(), accessStubLustreClientMount(access, "ghost-1"))
		requireMajorError(t, err, "could not find compute in SystemConfiguration: ghost-1")
	})

	t.Run("Rabbit's Storage missing", func(t *testing.T) {
		stub := newAccessStub()
		delete(stub.storages, "rabbit-1")
		_, _, err := check(stub, accessStubLustreClientMount(access, "compute-1"))
		requireMajorError(t, err, "could not get Storage")
	})

	t.Run("local file system takes the Rabbit from the device reference", func(t *testing.T) {
		stub := newAccessStub()
		offline, fenced, err := check(stub, accessStubLocalClientMount(access, "compute-1", "rabbit-1"))
		if offline || fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (false, false, nil)", offline, fenced, err)
		}
		if stub.gets["SystemConfiguration"] != 0 {
			t.Fatalf("SystemConfiguration was read %d times, want 0", stub.gets["SystemConfiguration"])
		}
	})

	t.Run("servers access is never offline", func(t *testing.T) {
		serversAccess := accessStubComputeAccess("unmounted")
		serversAccess.Spec.ClientReference = corev1.ObjectReference{}
		stub := newAccessStub()
		clientMount := accessStubLustreClientMount(serversAccess, "ghost-1")
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, serversAccess, &clientMount, newAccessSystemView(stub))
		if offline || fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (false, false, nil)", offline, fenced, err)
		}
	})
}

func TestAccessFencedLookupsUnchanged(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")

	t.Run("getFencedComputes skips a compute under no Rabbit", func(t *testing.T) {
		stub := newAccessStub()
		fenced, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "ghost-1"},
			[]dwsv1alpha7.ClientMount{accessStubLustreClientMount(access, "compute-1")}, newAccessSystemView(stub))
		if len(fenced) != 0 || err != nil {
			t.Fatalf("got (%v, %v), want (empty, nil)", fenced, err)
		}
	})

	t.Run("getFencedComputes returns a fenced compute that has no ClientMount", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-1"] = accessStubStorage("rabbit-1", map[string]dwsv1alpha7.ResourceStatus{"compute-2": dwsv1alpha7.FencedStatus})
		fenced, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "compute-2"},
			[]dwsv1alpha7.ClientMount{accessStubLustreClientMount(access, "compute-1")}, newAccessSystemView(stub))
		if len(fenced) != 1 || fenced[0] != "compute-2" || err != nil {
			t.Fatalf("got (%v, %v), want ([compute-2], nil)", fenced, err)
		}
	})

	t.Run("detectFencedComputes skips a compute under no Rabbit", func(t *testing.T) {
		stub := newAccessStub()
		if err := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "ghost-1"}, newAccessSystemView(stub)); err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})

	t.Run("detectFencedComputes reports a fenced compute", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-2"] = accessStubStorage("rabbit-2", map[string]dwsv1alpha7.ResourceStatus{"compute-3": dwsv1alpha7.FencedStatus})
		err := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "compute-3"}, newAccessSystemView(stub))
		if err == nil || err.Severity != dwsv1alpha7.SeverityFatal || !strings.Contains(err.Error(), "compute-3") {
			t.Fatalf("got %v, want a fatal error naming compute-3", err)
		}
	})
}

func TestAccessOfflineCheckSkipsExternalCompute(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")

	t.Run("external compute has no Rabbit to check", func(t *testing.T) {
		stub := newAccessStub()
		clientMount := accessStubLustreClientMount(access, "external-1")
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub))
		if offline || fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (false, false, nil)", offline, fenced, err)
		}
		if stub.gets["Storage"] != 0 {
			t.Fatalf("Storage was read %d times, want 0", stub.gets["Storage"])
		}
	})

	t.Run("external compute Disabled in SystemStatus is offline", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemStatus = accessStubSystemStatus(map[string]dwsv1alpha7.SystemNodeStatus{"external-1": dwsv1alpha7.SystemNodeStatusDisabled})
		clientMount := accessStubLustreClientMount(access, "external-1")
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub))
		if !offline || fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (true, false, nil)", offline, fenced, err)
		}
	})

	t.Run("compute listed as both attached and external is checked against its Rabbit", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration.Spec.ExternalComputeNodes = append(stub.systemConfiguration.Spec.ExternalComputeNodes,
			dwsv1alpha7.SystemConfigurationExternalComputeNode{Name: "compute-1"})
		stub.storages["rabbit-1"] = accessStubStorage("rabbit-1", map[string]dwsv1alpha7.ResourceStatus{"compute-1": dwsv1alpha7.FencedStatus})
		clientMount := accessStubLustreClientMount(access, "compute-1")
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub))
		if !offline || !fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (true, true, nil)", offline, fenced, err)
		}
	})
}

func TestAccessUnmountCompletesWithExternalCompute(t *testing.T) {
	stub := newAccessStub()
	access := accessStubComputeAccess("unmounted")
	nodes := []string{"compute-1", "external-1"}
	for _, node := range nodes {
		stub.clientMounts = append(stub.clientMounts, accessStubFinishedClientMount(access, node))
	}

	ready, err := accessStubReconciler(stub).getClientMountStatus(context.Background(), access, nodes, newAccessSystemView(stub))
	if !ready || err != nil {
		t.Fatalf("got (%v, %v), want (true, nil)", ready, err)
	}
}

func TestAccessFencedChecksSkipExternalCompute(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")
	clientList := []string{"compute-1", "external-1"}

	t.Run("getFencedComputes", func(t *testing.T) {
		stub := newAccessStub()
		reconciler, lines := accessStubLoggingReconciler(stub)
		fenced, err := reconciler.getFencedComputes(ctx, access, clientList,
			[]dwsv1alpha7.ClientMount{accessStubLustreClientMount(access, "compute-1")}, newAccessSystemView(stub))
		if len(fenced) != 0 || err != nil || len(*lines) != 0 {
			t.Fatalf("got (%v, %v) and log %v, want (empty, nil) and no log", fenced, err, *lines)
		}
	})

	t.Run("detectFencedComputes", func(t *testing.T) {
		stub := newAccessStub()
		reconciler, lines := accessStubLoggingReconciler(stub)
		if err := reconciler.detectFencedComputes(ctx, access, clientList, newAccessSystemView(stub)); err != nil || len(*lines) != 0 {
			t.Fatalf("got %v and log %v, want nil and no log", err, *lines)
		}
	})
}
