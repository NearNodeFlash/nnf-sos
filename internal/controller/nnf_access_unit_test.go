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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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
// updates holds the finalizers each updated object was written with, by namespace.
type accessStubClient struct {
	client.Client
	systemConfiguration *dwsv1alpha7.SystemConfiguration
	storages            map[string]*dwsv1alpha7.Storage
	systemStatus        *dwsv1alpha7.SystemStatus
	clientMounts        []dwsv1alpha7.ClientMount
	gets                map[string]int
	updates             map[string][]string
}

func (c *accessStubClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.updates[obj.GetNamespace()] = obj.GetFinalizers()
	return nil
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
		gets:    map[string]int{},
		updates: map[string][]string{},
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

	t.Run("the first Rabbit to list a compute wins", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration.Spec.StorageNodes[1].ComputesAccess = append(stub.systemConfiguration.Spec.StorageNodes[1].ComputesAccess,
			dwsv1alpha7.SystemConfigurationComputeNodeReference{Name: "compute-1", Index: 1})
		rabbit, found, err := newAccessSystemView(stub).rabbitForCompute(ctx, "compute-1")
		if rabbit != "rabbit-1" || !found || err != nil {
			t.Fatalf("got (%q, %v, %v), want (rabbit-1, true, nil)", rabbit, found, err)
		}
	})

	t.Run("no SystemConfiguration", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration = nil
		view := newAccessSystemView(stub)
		_, _, err := view.rabbitForCompute(ctx, "compute-1")
		requireMajorError(t, err, "could not get SystemConfiguration")

		_, err = view.isExternalCompute(ctx, "external-1")
		requireMajorError(t, err, "could not get SystemConfiguration")

		if stub.gets["SystemConfiguration"] != 1 {
			t.Fatalf("SystemConfiguration was read %d times, want 1", stub.gets["SystemConfiguration"])
		}
	})

	t.Run("external compute", func(t *testing.T) {
		view := newAccessSystemView(newAccessStub())
		for compute, want := range map[string]bool{"external-1": true, "compute-1": false, "ghost-1": false} {
			if external, err := view.isExternalCompute(ctx, compute); external != want || err != nil {
				t.Errorf("isExternalCompute(%s): got (%v, %v), want (%v, nil)", compute, external, err, want)
			}
		}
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
		stub := newAccessStub()
		view := newAccessSystemView(stub)
		if view.computeDisabled(ctx, "compute-1") || view.computeDisabled(ctx, "compute-2") {
			t.Fatal("got disabled, want not disabled")
		}
		if stub.gets["SystemStatus"] != 1 {
			t.Fatalf("SystemStatus was read %d times, want 1", stub.gets["SystemStatus"])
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

	// check reports a compute that could not be checked as the error.
	check := func(stub *accessStubClient, clientMount dwsv1alpha7.ClientMount) (bool, bool, error) {
		failures := &lookupFailures{}
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub), failures)
		if lookupErr := failures.resourceError(); err == nil && lookupErr != nil {
			err = lookupErr
		}
		return offline, fenced, err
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
		offline, fenced, err := check(newAccessStub(), accessStubLustreClientMount(access, "ghost-1"))
		if offline || fenced {
			t.Fatalf("got (%v, %v), want (false, false)", offline, fenced)
		}
		requireMajorDebugMessage(t, err, "Node: ghost-1: compute is not listed in SystemConfiguration")
	})

	t.Run("Rabbit's Storage missing", func(t *testing.T) {
		stub := newAccessStub()
		delete(stub.storages, "rabbit-1")
		offline, fenced, err := check(stub, accessStubLustreClientMount(access, "compute-1"))
		if offline || fenced {
			t.Fatalf("got (%v, %v), want (false, false)", offline, fenced)
		}
		requireMajorDebugMessage(t, err, "Node: compute-1: could not get the Storage for the compute's Rabbit (rabbit-1: stub \"rabbit-1\" not found)")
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
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, serversAccess, &clientMount, newAccessSystemView(stub), &lookupFailures{})
		if offline || fenced || err != nil {
			t.Fatalf("got (%v, %v, %v), want (false, false, nil)", offline, fenced, err)
		}
	})
}

func TestAccessFencedLookupsUnchanged(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")

	t.Run("getFencedComputes returns a fenced compute that has no ClientMount", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-1"] = accessStubStorage("rabbit-1", map[string]dwsv1alpha7.ResourceStatus{"compute-2": dwsv1alpha7.FencedStatus})
		fenced, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "compute-2"},
			[]dwsv1alpha7.ClientMount{accessStubLustreClientMount(access, "compute-1")}, newAccessSystemView(stub))
		if len(fenced) != 1 || fenced[0] != "compute-2" || err != nil {
			t.Fatalf("got (%v, %v), want ([compute-2], nil)", fenced, err)
		}
	})

	t.Run("detectFencedComputes reports a fenced compute", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-2"] = accessStubStorage("rabbit-2", map[string]dwsv1alpha7.ResourceStatus{"compute-3": dwsv1alpha7.FencedStatus})
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "compute-3"}, newAccessSystemView(stub))
		if fenceErr == nil || fenceErr.Severity != dwsv1alpha7.SeverityFatal || !strings.Contains(fenceErr.Error(), "compute-3") {
			t.Fatalf("got %v, want a fatal error naming compute-3", fenceErr)
		}
		if lookupErr != nil {
			t.Fatalf("got lookup error %v, want nil", lookupErr)
		}
	})

	t.Run("detectFencedComputes finds nothing wrong with healthy computes", func(t *testing.T) {
		stub := newAccessStub()
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "compute-3"}, newAccessSystemView(stub))
		if fenceErr != nil || lookupErr != nil {
			t.Fatalf("got (%v, %v), want (nil, nil)", fenceErr, lookupErr)
		}
	})
}

func TestAccessLookupFailureError(t *testing.T) {
	if err := (&lookupFailures{}).resourceError(); err != nil {
		t.Fatalf("got %v, want nil", err)
	}

	notListed := "Nodes: ghost-[1-2] (2): compute is not listed in SystemConfiguration"
	failures := &lookupFailures{notListed: []string{"ghost-2", "ghost-1"}}
	requireLookupError(t, failures.resourceError(), notListed, notListed)

	// The user message names neither the Rabbits nor the causes.
	unreadable := "Nodes: compute-[1-3] (3): could not get the Storage for the compute's Rabbit"
	failures.addStorageUnreadable("rabbit-2", errors.New("timed out"), "compute-3")
	failures.addStorageUnreadable("rabbit-1", errors.New("not found"), "compute-1", "compute-2")
	requireLookupError(t, failures.resourceError(), notListed+"; "+unreadable,
		notListed+"; "+unreadable+" (rabbit-1: not found; rabbit-2: timed out)")

	many := &lookupFailures{}
	for i := 1; i <= maxStorageCauses+2; i++ {
		many.addStorageUnreadable(fmt.Sprintf("rabbit-%d", i), errors.New("not found"), fmt.Sprintf("compute-%d", i))
	}
	unreadable = "Nodes: compute-[1-6] (6): could not get the Storage for the compute's Rabbit"
	requireLookupError(t, many.resourceError(), unreadable,
		unreadable+" (rabbit-1: not found; rabbit-2: not found; rabbit-3: not found; rabbit-4: not found; and 2 more)")
}

func TestAccessSupersededErrorsAreLogged(t *testing.T) {
	const lookupMessage = "Node: ghost-1: compute is not listed in SystemConfiguration"
	const mountMessage = "could not list ClientMounts"
	lookupErr := dwsv1alpha7.NewResourceError(lookupMessage).WithMajor()
	mountErr := dwsv1alpha7.NewResourceError(mountMessage)
	fenceErr := dwsv1alpha7.NewResourceError("fenced").WithFatal()

	tests := []struct {
		name      string
		passErr   error
		mountErr  *dwsv1alpha7.ResourceErrorInfo
		lookupErr *dwsv1alpha7.ResourceErrorInfo
		logged    []string
	}{
		{name: "a fenced compute is reported", passErr: fenceErr, mountErr: mountErr, lookupErr: lookupErr, logged: []string{mountMessage, lookupMessage}},
		{name: "the lookup failure is reported", passErr: lookupErr, mountErr: mountErr, lookupErr: lookupErr, logged: []string{mountMessage}},
		{name: "the mount failure is reported", passErr: mountErr, mountErr: mountErr, lookupErr: lookupErr, logged: []string{lookupMessage}},
		{name: "the only error is reported", passErr: lookupErr, lookupErr: lookupErr},
		{name: "nothing else was found", passErr: fenceErr},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{}
			logger := funcr.New(func(prefix, args string) { lines = append(lines, args) }, funcr.Options{})
			logSuperseded(logger, tc.passErr, tc.mountErr, tc.lookupErr)

			if len(lines) != len(tc.logged) {
				t.Fatalf("got log %v, want %d lines", lines, len(tc.logged))
			}
			for i, message := range tc.logged {
				if !strings.Contains(lines[i], message) {
					t.Fatalf("got log line %q, want it to contain %q", lines[i], message)
				}
			}
		})
	}
}

// The workflow shows only the user message, so an error without one reaches the user empty.
func TestAccessLookupFailureReachesWorkflowMessage(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("mounted")

	workflowMessage := func(lookupErr *dwsv1alpha7.ResourceErrorInfo) string {
		driverStatus := &dwsv1alpha7.WorkflowDriverStatus{}
		handleWorkflowError(lookupErr, driverStatus)
		if driverStatus.Status != dwsv1alpha7.StatusTransientCondition {
			t.Fatalf("got workflow status %q, want TransientCondition", driverStatus.Status)
		}
		return driverStatus.Message
	}

	t.Run("compute in neither list", func(t *testing.T) {
		stub := newAccessStub()
		_, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "ghost-1"}, newAccessSystemView(stub))
		want := "Internal error: Node: ghost-1: compute is not listed in SystemConfiguration"
		if got := workflowMessage(lookupErr); got != want {
			t.Fatalf("got workflow message %q, want %q", got, want)
		}
	})

	t.Run("no SystemConfiguration", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration = nil
		_, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1"}, newAccessSystemView(stub))
		want := "Internal error: unable to read the SystemConfiguration to check the compute nodes"
		if got := workflowMessage(lookupErr); got != want {
			t.Fatalf("got workflow message %q, want %q", got, want)
		}
	})
}

func TestAccessGetFencedComputesReportsFailedLookups(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")
	present := []dwsv1alpha7.ClientMount{accessStubLustreClientMount(access, "compute-1")}

	t.Run("computes in neither list", func(t *testing.T) {
		stub := newAccessStub()
		_, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "ghost-1", "ghost-2"}, present, newAccessSystemView(stub))
		requireMajorDebugMessage(t, err, "Nodes: ghost-[1-2] (2): compute is not listed in SystemConfiguration")
	})

	t.Run("Rabbit's Storage missing", func(t *testing.T) {
		stub := newAccessStub()
		delete(stub.storages, "rabbit-2")
		_, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "compute-3"}, present, newAccessSystemView(stub))
		requireLookupError(t, err, "Node: compute-3: could not get the Storage for the compute's Rabbit",
			"Node: compute-3: could not get the Storage for the compute's Rabbit (rabbit-2: stub \"rabbit-2\" not found)")
	})

	t.Run("no SystemConfiguration", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration = nil
		_, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "compute-2"}, present, newAccessSystemView(stub))
		requireMajorError(t, err, "could not get SystemConfiguration")
	})

	t.Run("a fenced compute is still returned beside an external one", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-1"] = accessStubStorage("rabbit-1", map[string]dwsv1alpha7.ResourceStatus{"compute-2": dwsv1alpha7.FencedStatus})
		fenced, err := accessStubReconciler(stub).getFencedComputes(ctx, access, []string{"compute-1", "compute-2", "external-1"}, present, newAccessSystemView(stub))
		if len(fenced) != 1 || fenced[0] != "compute-2" || err != nil {
			t.Fatalf("got (%v, %v), want ([compute-2], nil)", fenced, err)
		}
	})
}

func TestAccessUnmountReportsFencedLookupFailure(t *testing.T) {
	stub := newAccessStub()
	access := accessStubComputeAccess("unmounted")
	stub.clientMounts = []dwsv1alpha7.ClientMount{accessStubFinishedClientMount(access, "compute-1")}

	ready, err := accessStubReconciler(stub).getClientMountStatus(context.Background(), access, []string{"compute-1", "ghost-1"}, newAccessSystemView(stub))
	if ready {
		t.Fatal("got ready, want not ready")
	}
	requireMajorDebugMessage(t, err, "Node: ghost-1: compute is not listed in SystemConfiguration")
}

func TestAccessUnmountReportsOfflineCheckFailure(t *testing.T) {
	notListed := "Node: ghost-1: compute is not listed in SystemConfiguration"

	tests := []struct {
		name           string
		nodes          []string
		missingStorage string
		userMessage    string
		debugMessage   string
	}{
		{
			name:         "compute in neither list",
			nodes:        []string{"compute-1", "ghost-1"},
			userMessage:  notListed,
			debugMessage: notListed,
		},
		{
			name:           "two computes on a Rabbit whose Storage is missing",
			nodes:          []string{"compute-1", "compute-2", "compute-3"},
			missingStorage: "rabbit-1",
			userMessage:    "Nodes: compute-[1-2] (2): could not get the Storage for the compute's Rabbit",
			debugMessage:   "Nodes: compute-[1-2] (2): could not get the Storage for the compute's Rabbit (rabbit-1: stub \"rabbit-1\" not found)",
		},
		{
			name:           "every failure is reported, not only the first",
			nodes:          []string{"ghost-1", "compute-1", "compute-3"},
			missingStorage: "rabbit-2",
			userMessage:    notListed + "; Node: compute-3: could not get the Storage for the compute's Rabbit",
			debugMessage:   notListed + "; Node: compute-3: could not get the Storage for the compute's Rabbit (rabbit-2: stub \"rabbit-2\" not found)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newAccessStub()
			delete(stub.storages, tc.missingStorage)
			access := accessStubComputeAccess("unmounted")
			for _, node := range tc.nodes {
				stub.clientMounts = append(stub.clientMounts, accessStubFinishedClientMount(access, node))
			}

			ready, err := accessStubReconciler(stub).getClientMountStatus(context.Background(), access, tc.nodes, newAccessSystemView(stub))
			if ready {
				t.Fatal("got ready, want not ready")
			}
			requireLookupError(t, err, tc.userMessage, tc.debugMessage)
		})
	}
}

func TestAccessDeleteReportsOfflineCheckFailure(t *testing.T) {
	t.Setenv("NNF_CHILD_DELETION_TIMEOUT_SECONDS", "")
	stub := newAccessStub()
	stub.storages["rabbit-2"] = accessStubStorage("rabbit-2", map[string]dwsv1alpha7.ResourceStatus{"compute-3": dwsv1alpha7.OfflineStatus})
	access := accessStubComputeAccess("unmounted")
	for _, node := range []string{"ghost-1", "compute-1", "compute-3", "ghost-2"} {
		stub.clientMounts = append(stub.clientMounts, accessStubFinishedClientMount(access, node))
	}

	err := accessStubReconciler(stub).removeOfflineClientMounts(context.Background(), access, newAccessSystemView(stub))
	requireMajorDebugMessage(t, err, "Nodes: ghost-[1-2] (2): compute is not listed in SystemConfiguration")

	// Only the offline compute loses its finalizer, though it follows a compute that could not be checked.
	if finalizers, updated := stub.updates["compute-3"]; !updated || len(finalizers) != 0 || len(stub.updates) != 1 {
		t.Fatalf("got updates %v, want only compute-3 with no finalizers", stub.updates)
	}
}

func TestAccessDetectFencedComputesReportsFailedLookups(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("mounted")

	t.Run("a fenced compute and one in neither list", func(t *testing.T) {
		stub := newAccessStub()
		stub.storages["rabbit-2"] = accessStubStorage("rabbit-2", map[string]dwsv1alpha7.ResourceStatus{"compute-3": dwsv1alpha7.FencedStatus})
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-3", "ghost-1"}, newAccessSystemView(stub))
		if fenceErr == nil || fenceErr.Severity != dwsv1alpha7.SeverityFatal || !strings.Contains(fenceErr.Error(), "compute-3") {
			t.Fatalf("got %v, want a fatal error naming compute-3", fenceErr)
		}
		requireMajorDebugMessage(t, lookupErr, "Node: ghost-1: compute is not listed in SystemConfiguration")
	})

	t.Run("computes in neither list", func(t *testing.T) {
		stub := newAccessStub()
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "ghost-2", "ghost-1"}, newAccessSystemView(stub))
		if fenceErr != nil {
			t.Fatalf("got fence error %v, want nil", fenceErr)
		}
		requireMajorDebugMessage(t, lookupErr, "Nodes: ghost-[1-2] (2): compute is not listed in SystemConfiguration")
	})

	t.Run("Rabbit's Storage missing", func(t *testing.T) {
		stub := newAccessStub()
		delete(stub.storages, "rabbit-1")
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1", "compute-2", "compute-3"}, newAccessSystemView(stub))
		if fenceErr != nil {
			t.Fatalf("got fence error %v, want nil", fenceErr)
		}
		requireLookupError(t, lookupErr, "Nodes: compute-[1-2] (2): could not get the Storage for the compute's Rabbit",
			"Nodes: compute-[1-2] (2): could not get the Storage for the compute's Rabbit (rabbit-1: stub \"rabbit-1\" not found)")
	})

	t.Run("no SystemConfiguration", func(t *testing.T) {
		stub := newAccessStub()
		stub.systemConfiguration = nil
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, access, []string{"compute-1"}, newAccessSystemView(stub))
		if fenceErr != nil {
			t.Fatalf("got fence error %v, want nil", fenceErr)
		}
		if lookupErr == nil {
			t.Fatal("got no lookup error, want one")
		}
		requireMajorError(t, lookupErr, "could not get SystemConfiguration")
	})

	t.Run("servers access", func(t *testing.T) {
		serversAccess := accessStubComputeAccess("mounted")
		serversAccess.Spec.ClientReference = corev1.ObjectReference{}
		stub := newAccessStub()
		fenceErr, lookupErr := accessStubReconciler(stub).detectFencedComputes(ctx, serversAccess, []string{"ghost-1"}, newAccessSystemView(stub))
		if fenceErr != nil || lookupErr != nil {
			t.Fatalf("got (%v, %v), want (nil, nil)", fenceErr, lookupErr)
		}
	})
}

func TestAccessOfflineCheckSkipsExternalCompute(t *testing.T) {
	ctx := context.Background()
	access := accessStubComputeAccess("unmounted")

	t.Run("external compute has no Rabbit to check", func(t *testing.T) {
		stub := newAccessStub()
		clientMount := accessStubLustreClientMount(access, "external-1")
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub), &lookupFailures{})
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
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub), &lookupFailures{})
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
		offline, fenced, err := accessStubReconciler(stub).checkOfflineOrFencedCompute(ctx, access, &clientMount, newAccessSystemView(stub), &lookupFailures{})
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
		fenceErr, lookupErr := reconciler.detectFencedComputes(ctx, access, clientList, newAccessSystemView(stub))
		if fenceErr != nil || lookupErr != nil || len(*lines) != 0 {
			t.Fatalf("got (%v, %v) and log %v, want (nil, nil) and no log", fenceErr, lookupErr, *lines)
		}
	})
}

// accessStubUnclaimedClientMount has no finalizer and was created age before now.
func accessStubUnclaimedClientMount(access *nnfv1alpha11.NnfAccess, node string, now time.Time, age time.Duration) dwsv1alpha7.ClientMount {
	clientMount := accessStubLustreClientMount(access, node)
	clientMount.CreationTimestamp = metav1.NewTime(now.Add(-age))
	return clientMount
}

func requireMajorDebugMessage(t *testing.T, err error, want string) {
	t.Helper()
	info, ok := err.(*dwsv1alpha7.ResourceErrorInfo)
	if !ok {
		t.Fatalf("got error %v of type %T, want *ResourceErrorInfo", err, err)
	}
	if info.DebugMessage != want {
		t.Fatalf("got message %q, want %q", info.DebugMessage, want)
	}
	if info.Severity != dwsv1alpha7.SeverityMajor {
		t.Fatalf("got severity %q, want Major", info.Severity)
	}
}

func requireLookupError(t *testing.T, err error, userMessage string, debugMessage string) {
	t.Helper()
	requireMajorDebugMessage(t, err, debugMessage)
	if got := err.(*dwsv1alpha7.ResourceErrorInfo).UserMessage; got != userMessage {
		t.Fatalf("got user message %q, want %q", got, userMessage)
	}
}

func TestAccessUnclaimedPastTimeout(t *testing.T) {
	now := time.Now()
	timeout := 300 * time.Second
	access := accessStubComputeAccess("mounted")

	claimed := accessStubFinishedClientMount(access, "compute-1")
	claimed.CreationTimestamp = metav1.NewTime(now.Add(-400 * time.Second))
	young := accessStubUnclaimedClientMount(access, "compute-2", now, 10*time.Second)
	old := accessStubUnclaimedClientMount(access, "compute-3", now, 400*time.Second)
	older := accessStubUnclaimedClientMount(access, "compute-4", now, 500*time.Second)

	tests := []struct {
		name         string
		clientMounts []dwsv1alpha7.ClientMount
		timedOut     string
		waiting      bool
	}{
		{name: "claimed, young and old together", clientMounts: []dwsv1alpha7.ClientMount{claimed, young, old}, timedOut: "compute-3", waiting: true},
		{name: "all claimed", clientMounts: []dwsv1alpha7.ClientMount{claimed}},
		{name: "only young", clientMounts: []dwsv1alpha7.ClientMount{young}, waiting: true},
		{name: "two past the timeout", clientMounts: []dwsv1alpha7.ClientMount{old, claimed, older}, timedOut: "compute-3 compute-4"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			timedOut, waiting := unclaimedPastTimeout(tc.clientMounts, timeout, now)
			if strings.Join(timedOut, " ") != tc.timedOut || waiting != tc.waiting {
				t.Fatalf("got (%v, %v), want ([%s], %v)", timedOut, waiting, tc.timedOut, tc.waiting)
			}
		})
	}
}

func TestAccessNodesForError(t *testing.T) {
	tests := []struct {
		names []string
		want  string
	}{
		{names: []string{"compute-1"}, want: "Node: compute-1"},
		{names: []string{"compute-3", "compute-1", "compute-2"}, want: "Nodes: compute-[1-3] (3)"},
		{names: []string{"ghost-1", "ghost-1"}, want: "Node: ghost-1"},
		{names: []string{"ghost-2", "", "ghost-1", "ghost-2"}, want: "Nodes: ghost-[1-2] (2)"},
		{names: []string{"", ""}, want: "Node: (no name)"},
	}

	for _, tc := range tests {
		if got := nodesForError(tc.names); got != tc.want {
			t.Errorf("nodesForError(%q): got %q, want %q", tc.names, got, tc.want)
		}
	}
}

func TestAccessPassError(t *testing.T) {
	fenceErr := dwsv1alpha7.NewResourceError("fenced").WithFatal()
	minorStateErr := dwsv1alpha7.NewResourceError("mount failed")
	majorStateErr := dwsv1alpha7.NewResourceError("mount failed").WithMajor()
	fatalStateErr := dwsv1alpha7.NewResourceError("mount failed").WithFatal()
	lookupErr := dwsv1alpha7.NewResourceError("lookup failed").WithMajor()

	tests := []struct {
		name      string
		fenceErr  *dwsv1alpha7.ResourceErrorInfo
		stateErr  *dwsv1alpha7.ResourceErrorInfo
		lookupErr *dwsv1alpha7.ResourceErrorInfo
		want      error
	}{
		{name: "a fenced compute comes first", fenceErr: fenceErr, stateErr: fatalStateErr, lookupErr: lookupErr, want: fenceErr},
		{name: "a failed lookup outranks a less severe mount or unmount failure", stateErr: minorStateErr, lookupErr: lookupErr, want: lookupErr},
		{name: "the mount or unmount failure wins a tie", stateErr: majorStateErr, lookupErr: lookupErr, want: majorStateErr},
		{name: "a more severe mount or unmount failure outranks a failed lookup", stateErr: fatalStateErr, lookupErr: lookupErr, want: fatalStateErr},
		{name: "a mount or unmount failure alone", stateErr: minorStateErr, want: minorStateErr},
		{name: "a failed lookup alone", lookupErr: lookupErr, want: lookupErr},
		{name: "nothing wrong", want: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := passError(tc.fenceErr, tc.stateErr, tc.lookupErr); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAccessReportsEveryUnclaimedNode(t *testing.T) {
	t.Setenv("NNF_CHILD_RESOURCE_TIMEOUT_SECONDS", "1")
	ctx := context.Background()
	now := time.Now()
	access := accessStubComputeAccess("mounted")

	status := func(nodes []string, age time.Duration) (bool, error) {
		stub := newAccessStub()
		for _, node := range nodes {
			stub.clientMounts = append(stub.clientMounts, accessStubUnclaimedClientMount(access, node, now, age))
		}
		return accessStubReconciler(stub).getClientMountStatus(ctx, access, nodes, newAccessSystemView(stub))
	}

	t.Run("three nodes past the timeout", func(t *testing.T) {
		ready, err := status([]string{"compute-1", "compute-2", "compute-3"}, 10*time.Second)
		if ready {
			t.Fatal("got ready, want not ready")
		}
		requireMajorDebugMessage(t, err, "Nodes: compute-[1-3] (3): ClientMount has not been reconciled after 1 seconds")
	})

	t.Run("one node past the timeout keeps today's text", func(t *testing.T) {
		_, err := status([]string{"compute-1"}, 10*time.Second)
		requireMajorDebugMessage(t, err, "Node: compute-1: ClientMount has not been reconciled after 1 seconds")
	})

	t.Run("unclaimed but inside the timeout keeps waiting", func(t *testing.T) {
		ready, err := status([]string{"compute-1", "compute-2"}, 0)
		if ready || err != nil {
			t.Fatalf("got (%v, %v), want (false, nil)", ready, err)
		}
	})
}
