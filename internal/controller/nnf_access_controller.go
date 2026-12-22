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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/exp/slices"
	"golang.org/x/sync/errgroup"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dwsv1alpha7 "github.com/DataWorkflowServices/dws/api/v1alpha7"
	"github.com/DataWorkflowServices/dws/utils/updater"
	nnfv1alpha11 "github.com/NearNodeFlash/nnf-sos/api/v1alpha11"
	"github.com/NearNodeFlash/nnf-sos/internal/controller/metrics"
	"github.com/NearNodeFlash/nnf-sos/pkg/helpers"
)

// NnfAccessReconciler reconciles a NnfAccess object
type NnfAccessReconciler struct {
	client.Client
	Log    logr.Logger
	Scheme *kruntime.Scheme
}

const (
	// finalizerNnfAccess defines the key used for the finalizer
	finalizerNnfAccess = "nnf.cray.hpe.com/nnf_access"

	// NnfAccessAnnotation is an annotation applied to the NnfStorage object used to
	// prevent multiple accesses to a non-clustered file system
	NnfAccessAnnotation = "nnf.cray.hpe.com/access"

	// maxFoldedRanges bounds the node list in an error, so it stays small for a job of any size
	maxFoldedRanges = 64

	// maxStorageCauses bounds the Rabbits named in a debug message when many Storages cannot be read
	maxStorageCauses = 4
)

//+kubebuilder:rbac:groups=nnf.cray.hpe.com,resources=nnfaccesses,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=nnf.cray.hpe.com,resources=nnfaccesses/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=nnf.cray.hpe.com,resources=nnfaccesses/finalizers,verbs=update
//+kubebuilder:rbac:groups=nnf.cray.hpe.com,resources=nnfstorages,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=nnf.cray.hpe.com,resources=nnfstorages/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=dataworkflowservices.github.io,resources=clientmounts,verbs=get;list;watch;create;update;patch;delete;deletecollection
//+kubebuilder:rbac:groups=dataworkflowservices.github.io,resources=clientmounts/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=dataworkflowservices.github.io,resources=systemstatuses,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *NnfAccessReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, err error) {
	log := r.Log.WithValues("NnfAccess", req.NamespacedName)

	metrics.NnfAccessReconcilesTotal.Inc()

	access := &nnfv1alpha11.NnfAccess{}
	if err := r.Get(ctx, req.NamespacedName, access); err != nil {
		// ignore not-found errors, since they can't be fixed by an immediate
		// requeue (we'll need to wait for a new notification), and we can get them
		// on deleted requests.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	statusUpdater := updater.NewStatusUpdater[*nnfv1alpha11.NnfAccessStatus](access)
	defer func() { err = statusUpdater.CloseWithStatusUpdate(ctx, r.Client.Status(), err) }()
	defer func() { access.Status.SetResourceErrorAndLog(err, log) }()

	view := newAccessSystemView(r.Client)

	// Reset the status block if the desired state has changed. This runs before any lookup
	// that can fail, so an error the controller records from its own lookups belongs to the
	// current desired state. Errors copied from NnfNodeBlockStorage children can still predate
	// it until those children process the new spec.
	if access.GetDeletionTimestamp().IsZero() && controllerutil.ContainsFinalizer(access, finalizerNnfAccess) && access.Spec.DesiredState != access.Status.State {
		access.Status.State = access.Spec.DesiredState
		access.Status.Ready = false
		access.Status.Error = nil

		return ctrl.Result{Requeue: true}, nil
	}

	// Create a list of names of the client nodes. This is pulled from either
	// the Computes resource specified in the ClientReference or the NnfStorage
	// resource when no ClientReference is provided. These correspond to mounting
	// the compute nodes during PreRun and mounting the rabbit nodes for data
	// movement.
	clientList, err := r.getClientList(ctx, access)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Pick one or more devices for each client to mount. Each client gets one device
	// when access.spec.target=single (used for computes), and each client gets as many
	// devices as it has access to when access.spec.target=all (used for rabbits).
	storageMapping, err := r.mapClientStorage(ctx, access, clientList)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !access.GetDeletionTimestamp().IsZero() {
		if !controllerutil.ContainsFinalizer(access, finalizerNnfAccess) {
			return ctrl.Result{}, nil
		}

		deleteStatus, err := dwsv1alpha7.DeleteChildren(ctx, r.Client, r.getChildObjects(), access)
		if err != nil {
			return ctrl.Result{}, err
		}

		if !deleteStatus.Complete() {
			err := r.removeOfflineClientMounts(ctx, access, view)
			if err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}

		err = r.removeBlockStorageAccess(ctx, access, storageMapping)
		if err != nil {
			return ctrl.Result{}, err
		}

		// Unlock the NnfStorage so it can be used by another NnfAccess
		if err = r.unlockStorage(ctx, access); err != nil {
			return ctrl.Result{}, err
		}

		controllerutil.RemoveFinalizer(access, finalizerNnfAccess)
		if err := r.Update(ctx, access); err != nil {
			if !apierrors.IsConflict(err) {
				return ctrl.Result{}, err
			}

			return ctrl.Result{Requeue: true}, nil
		}

		return ctrl.Result{}, nil
	}

	// Add the finalizer if it doesn't exist
	if !controllerutil.ContainsFinalizer(access, finalizerNnfAccess) {
		controllerutil.AddFinalizer(access, finalizerNnfAccess)
		if err := r.Update(ctx, access); err != nil {
			if !apierrors.IsConflict(err) {
				return ctrl.Result{}, err
			}

			return ctrl.Result{Requeue: true}, nil
		}

		return ctrl.Result{}, nil
	}

	var result *ctrl.Result = nil

	if access.Status.State == "mounted" {
		var mountErr *dwsv1alpha7.ResourceErrorInfo
		result, err = r.mount(ctx, access, clientList, storageMapping, view)
		if err != nil {
			mountErr = dwsv1alpha7.NewResourceError("").WithError(err).WithUserMessage("unable to mount file system on client nodes")
		}

		// Check for fenced computes after every mount attempt. Fence errors
		// take priority over any transient mount error so that flux can stop
		// waiting and kill the job.
		fenceErr, lookupErr := r.detectFencedComputes(ctx, access, clientList, view)
		if passErr := passError(fenceErr, mountErr, lookupErr); passErr != nil {
			logSupersededLookup(log, passErr, lookupErr)

			// Ready may be left over from a pass with a different set of clients.
			access.Status.Ready = false
			return ctrl.Result{}, passErr
		}
	} else {
		result, err = r.unmount(ctx, access, clientList, storageMapping, view)
		if err != nil {
			return ctrl.Result{}, dwsv1alpha7.NewResourceError("").WithError(err).WithUserMessage("unable to unmount file system from client nodes")
		}
	}

	if result != nil {
		return *result, nil
	}

	// After unmount completes, check for fenced computes. Unmount errors
	// from non-fenced nodes have already been returned above.
	if access.Status.State == "unmounted" {
		fenceErr, lookupErr := r.detectFencedComputes(ctx, access, clientList, view)
		if passErr := passError(fenceErr, nil, lookupErr); passErr != nil {
			logSupersededLookup(log, passErr, lookupErr)
			access.Status.Ready = false
			return ctrl.Result{}, passErr
		}
	}

	if access.Status.Ready == false {
		log.Info("State achieved", "State", access.Status.State)
	}

	access.Status.Ready = true
	access.Status.Error = nil

	return ctrl.Result{}, nil
}

// passError picks what one pass reports: a fenced compute first, then the more severe of the
// mount or unmount failure and the compute that could not be checked for fencing. The mount or
// unmount failure wins a tie.
func passError(fenceErr *dwsv1alpha7.ResourceErrorInfo, stateErr *dwsv1alpha7.ResourceErrorInfo, lookupErr *dwsv1alpha7.ResourceErrorInfo) error {
	if fenceErr != nil {
		return fenceErr
	}

	// An unlisted compute normally has no namespace, so creating its ClientMount fails with a
	// Minor error on every pass. That must not hide the Major error that names the compute.
	if stateErr != nil && (lookupErr == nil || !moreSevere(lookupErr.Severity, stateErr.Severity)) {
		return stateErr
	}

	if lookupErr != nil {
		return lookupErr
	}

	return nil
}

// logSupersededLookup keeps a lookup failure in the log when the pass reports another error.
func logSupersededLookup(log logr.Logger, passErr error, lookupErr *dwsv1alpha7.ResourceErrorInfo) {
	if lookupErr != nil && passErr != error(lookupErr) {
		log.Info("compute lookup failure superseded by another error", "Severity", lookupErr.Severity, "Message", lookupErr.Error())
	}
}

func moreSevere(a dwsv1alpha7.ResourceErrorSeverity, b dwsv1alpha7.ResourceErrorSeverity) bool {
	rank := map[dwsv1alpha7.ResourceErrorSeverity]int{
		dwsv1alpha7.SeverityMinor: 0,
		dwsv1alpha7.SeverityMajor: 1,
		dwsv1alpha7.SeverityFatal: 2,
	}

	return rank[a] > rank[b]
}

func (r *NnfAccessReconciler) mount(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientList []string, storageMapping map[string][]dwsv1alpha7.ClientMountInfo, view *accessSystemView) (*ctrl.Result, error) {
	// Lock the NnfStorage by adding an annotation with the name/namespace for this
	// NnfAccess. This is used for non-clustered file systems that can only be mounted
	// from a single host.
	wait, err := r.lockStorage(ctx, access)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to lock storage").WithError(err)
	}

	if wait {
		return &ctrl.Result{RequeueAfter: time.Second}, nil
	}

	// Request that the devices be made available on the correct nodes
	err = r.addBlockStorageAccess(ctx, access, storageMapping)
	if err != nil {
		if apierrors.IsConflict(err) {
			return &ctrl.Result{RequeueAfter: time.Second * 2}, nil
		}

		return nil, dwsv1alpha7.NewResourceError("unable to add endpoints to NnfNodeStorage").WithError(err)
	}

	// Wait for all the devices to be made available on the correct nodes
	ready, err := r.getBlockStorageAccessStatus(ctx, access, storageMapping)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to check endpoints for NnfNodeStorage").WithError(err)
	}

	if !ready {
		// Don't report Ready based on an earlier mount while storage groups for
		// new clients are still pending.
		access.Status.Ready = false
		return &ctrl.Result{RequeueAfter: time.Second * 2}, nil
	}

	// Create the ClientMount resources. One ClientMount resource is created per client
	err = r.manageClientMounts(ctx, access, storageMapping)
	if err != nil {
		if apierrors.IsConflict(err) {
			return &ctrl.Result{}, nil
		}

		return nil, dwsv1alpha7.NewResourceError("unable to create ClientMount resources").WithError(err)
	}

	// Aggregate the status from all the ClientMount resources
	ready, err = r.getClientMountStatus(ctx, access, clientList, view)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to check ClientMount status").WithError(err)
	}

	// Wait for all of the ClientMounts to be ready
	if ready == false {
		return &ctrl.Result{RequeueAfter: time.Minute}, nil
	}

	return nil, nil
}

func (r *NnfAccessReconciler) unmount(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientList []string, storageMapping map[string][]dwsv1alpha7.ClientMountInfo, view *accessSystemView) (*ctrl.Result, error) {
	// Update client mounts to trigger unmount operation
	err := r.manageClientMounts(ctx, access, storageMapping)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to update ClientMount resources").WithError(err)
	}

	// Aggregate the status from all the ClientMount resources
	ready, err := r.getClientMountStatus(ctx, access, clientList, view)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to get ClientMount status").WithError(err)
	}

	// Wait for all of the ClientMounts to be ready
	if ready == false {
		return &ctrl.Result{RequeueAfter: time.Second}, nil
	}

	err = r.removeBlockStorageAccess(ctx, access, storageMapping)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to remove NnfNodeStorage endpoints").WithError(err)
	}

	// Wait for all the devices to be removed from the correct nodes
	ready, err = r.getBlockStorageAccessStatus(ctx, access, storageMapping)
	if err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to check endpoints for NnfNodeStorage").WithError(err)
	}

	if !ready {
		return &ctrl.Result{RequeueAfter: time.Second * 2}, nil
	}

	// Unlock the NnfStorage so it can be used by another NnfAccess
	if err = r.unlockStorage(ctx, access); err != nil {
		return nil, dwsv1alpha7.NewResourceError("unable to unlock storage").WithError(err)
	}

	return nil, nil
}

// lockStorage applies an annotation to the NnfStorage resource with the name and namespace of the NnfAccess resource.
// This acts as a lock to prevent multiple NnfAccess resources from mounting the same file system. This is only necessary
// for non-clustered file systems
func (r *NnfAccessReconciler) lockStorage(ctx context.Context, access *nnfv1alpha11.NnfAccess) (bool, error) {

	if access.Spec.StorageReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name() {
		return false, fmt.Errorf("invalid StorageReference kind %s", access.Spec.StorageReference.Kind)
	}

	namespacedName := types.NamespacedName{
		Name:      access.Spec.StorageReference.Name,
		Namespace: access.Spec.StorageReference.Namespace,
	}

	nnfStorage := &nnfv1alpha11.NnfStorage{}
	if err := r.Get(ctx, namespacedName, nnfStorage); err != nil {
		return false, err
	}

	// Use domain-qualified finalizer to avoid conflicts with other controllers
	finalizerName := "nnf.cray.hpe.com/" + access.Name
	if !controllerutil.ContainsFinalizer(nnfStorage, finalizerName) {
		controllerutil.AddFinalizer(nnfStorage, finalizerName)
	}

	// Clustered file systems don't need to add the annotation
	if nnfStorage.Spec.FileSystemType == "xfs" {
		// Read the current annotations and make an empty map if necessary
		annotations := nnfStorage.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}

		// Check if the NnfAccess annotation exists. If it does, check if it matches the
		// information from this NnfAccess. If they don't match then the storage is mounted
		// somewhere already and can't be used until it's unmounted.
		value := access.Name + "/" + access.Namespace
		annotation, exists := annotations[NnfAccessAnnotation]
		if exists {
			if annotation == value {
				return false, nil
			}

			return true, nil
		}

		// Update the NnfStorage resource to add the annotation
		annotations[NnfAccessAnnotation] = value
		nnfStorage.SetAnnotations(annotations)
	}

	if err := r.Update(ctx, nnfStorage); err != nil {
		return false, err
	}

	return false, nil
}

// unlockStorage removes the NnfAccess annotation from an NnfStorage resource if it was added from lockStorage()
func (r *NnfAccessReconciler) unlockStorage(ctx context.Context, access *nnfv1alpha11.NnfAccess) error {
	nnfStorage := &nnfv1alpha11.NnfStorage{}

	if access.Spec.StorageReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name() {
		return nil
	}

	namespacedName := types.NamespacedName{
		Name:      access.Spec.StorageReference.Name,
		Namespace: access.Spec.StorageReference.Namespace,
	}

	if err := r.Get(ctx, namespacedName, nnfStorage); err != nil {
		return err
	}

	if nnfStorage.Spec.FileSystemType == "xfs" {
		annotations := nnfStorage.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		value, exists := annotations[NnfAccessAnnotation]
		if !exists {
			return nil
		}

		// Only unlock the NnfStorage if this NnfAccess was the one that
		// added the lock. The value of the annotation is the name/namespace
		// of the NnfAccess that applied the lock.
		if value != access.Name+"/"+access.Namespace {
			return nil
		}

		delete(annotations, NnfAccessAnnotation)
		nnfStorage.SetAnnotations(annotations)
	}

	// Use domain-qualified finalizer to match the one added in lockStorage
	finalizerName := "nnf.cray.hpe.com/" + access.Name
	if controllerutil.ContainsFinalizer(nnfStorage, finalizerName) {
		controllerutil.RemoveFinalizer(nnfStorage, finalizerName)
	}

	err := r.Update(ctx, nnfStorage)
	if err != nil {
		return err
	}

	return nil
}

// getClientList returns the list of client node names from either the Computes resource of the NnfStorage resource
func (r *NnfAccessReconciler) getClientList(ctx context.Context, access *nnfv1alpha11.NnfAccess) ([]string, error) {
	if access.Spec.ClientReference != (corev1.ObjectReference{}) {
		return r.getClientListFromClientReference(ctx, access)
	}

	return r.getClientListFromStorageReference(ctx, access)
}

// getClientListFromClientReference returns a list of client nodes names from the Computes resource
func (r *NnfAccessReconciler) getClientListFromClientReference(ctx context.Context, access *nnfv1alpha11.NnfAccess) ([]string, error) {
	computes := &dwsv1alpha7.Computes{}

	if access.Spec.ClientReference.Kind != reflect.TypeOf(dwsv1alpha7.Computes{}).Name() {
		return nil, fmt.Errorf("Invalid ClientReference kind %s", access.Spec.ClientReference.Kind)
	}

	namespacedName := types.NamespacedName{
		Name:      access.Spec.ClientReference.Name,
		Namespace: access.Spec.ClientReference.Namespace,
	}

	if err := r.Get(ctx, namespacedName, computes); err != nil {
		return nil, err
	}

	clients := []string{}
	for _, c := range computes.Data {
		clients = append(clients, c.Name)
	}

	return clients, nil
}

// getClientListFromStorageReference returns a list of client node names from the NnfStorage resource. This is the list of Rabbit
// nodes that host the storage
func (r *NnfAccessReconciler) getClientListFromStorageReference(ctx context.Context, access *nnfv1alpha11.NnfAccess) ([]string, error) {

	if access.Spec.StorageReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name() {
		return nil, fmt.Errorf("Invalid StorageReference kind %s", access.Spec.StorageReference.Kind)
	}

	namespacedName := types.NamespacedName{
		Name:      access.Spec.StorageReference.Name,
		Namespace: access.Spec.StorageReference.Namespace,
	}

	nnfStorage := &nnfv1alpha11.NnfStorage{}
	if err := r.Get(ctx, namespacedName, nnfStorage); err != nil {
		return nil, err
	}

	clients := []string{}
	for _, allocationSetSpec := range nnfStorage.Spec.AllocationSets {
		if nnfStorage.Spec.FileSystemType == "lustre" {
			if allocationSetSpec.NnfStorageLustreSpec.TargetType != "ost" {
				continue
			}
		}

		for _, node := range allocationSetSpec.Nodes {
			clients = append(clients, node.Name)
		}
	}

	return clients, nil
}

// mapClientStorage returns a map of the clients with a list of mounts to make. This picks a device for each client
func (r *NnfAccessReconciler) mapClientStorage(ctx context.Context, access *nnfv1alpha11.NnfAccess, clients []string) (map[string][]dwsv1alpha7.ClientMountInfo, error) {
	nnfStorage := &nnfv1alpha11.NnfStorage{}

	if access.Spec.StorageReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name() {
		return nil, fmt.Errorf("Invalid StorageReference kind %s", access.Spec.StorageReference.Kind)
	}

	namespacedName := types.NamespacedName{
		Name:      access.Spec.StorageReference.Name,
		Namespace: access.Spec.StorageReference.Namespace,
	}

	if err := r.Get(ctx, namespacedName, nnfStorage); err != nil {
		return nil, err
	}

	// Call a helper function depending on the storage type
	for i := range nnfStorage.Spec.AllocationSets {
		var storageMapping map[string][]dwsv1alpha7.ClientMountInfo
		var err error

		if nnfStorage.Spec.FileSystemType == "lustre" {
			storageMapping, err = r.mapClientNetworkStorage(ctx, access, clients, nnfStorage, i)
		} else {
			storageMapping, err = r.mapClientLocalStorage(ctx, access, clients, nnfStorage, i)
		}

		if err != nil {
			return nil, err
		}

		if storageMapping != nil {
			return storageMapping, nil
		}
	}

	return nil, nil
}

// mapClientNetworkStorage provides the Lustre MGS address information for the clients. All clients get the same
// mount information
func (r *NnfAccessReconciler) mapClientNetworkStorage(ctx context.Context, access *nnfv1alpha11.NnfAccess, clients []string, nnfStorage *nnfv1alpha11.NnfStorage, setIndex int) (map[string][]dwsv1alpha7.ClientMountInfo, error) {
	storageMapping := make(map[string][]dwsv1alpha7.ClientMountInfo)

	for _, client := range clients {
		mountInfo := dwsv1alpha7.ClientMountInfo{}
		mountInfo.Type = nnfStorage.Spec.FileSystemType
		mountInfo.TargetType = "directory"
		mountInfo.MountPath = access.Spec.MountPath
		mountInfo.Device.Type = dwsv1alpha7.ClientMountDeviceTypeLustre
		mountInfo.Device.Lustre = &dwsv1alpha7.ClientMountDeviceLustre{}
		mountInfo.Device.Lustre.FileSystemName = nnfStorage.Status.FileSystemName
		mountInfo.Device.Lustre.MgsAddresses = nnfStorage.Status.MgsAddress

		// Make it easy for the nnf-dm daemon to find the NnfStorage.
		mountInfo.Device.DeviceReference = &dwsv1alpha7.ClientMountDeviceReference{
			ObjectReference: access.Spec.StorageReference,
		}

		// The ClientMount reconciler turns these into the $USERID and $GROUPID command
		// variables, so they must be set even when the mount doesn't set permissions.
		mountInfo.UserID = access.Spec.UserID
		mountInfo.GroupID = access.Spec.GroupID

		storageMapping[client] = append(storageMapping[client], mountInfo)
	}

	return storageMapping, nil
}

// mapClientLocalStorage picks storage device(s) for each client to access based on locality information
// from the (DWS) Storage resources.
func (r *NnfAccessReconciler) mapClientLocalStorage(ctx context.Context, access *nnfv1alpha11.NnfAccess, clients []string, nnfStorage *nnfv1alpha11.NnfStorage, setIndex int) (map[string][]dwsv1alpha7.ClientMountInfo, error) {
	allocationSetSpec := nnfStorage.Spec.AllocationSets[setIndex]

	// Use information from the NnfStorage resource to determine how many allocations
	// are on each Rabbit (allocationCount) and how many NnfNodeStorage resources were
	// created for each Rabbit (instanceCount). instanceCount will be greater than one
	// if the same Rabbit was listed multiple times in the Servers resource.
	storageCountMap := make(map[string]struct {
		allocationCount int
		instanceCount   int
	})

	for _, node := range allocationSetSpec.Nodes {
		storageCount, exists := storageCountMap[node.Name]
		if exists {
			storageCount.allocationCount += node.Count
			storageCount.instanceCount += 1
			storageCountMap[node.Name] = storageCount
		} else {
			storageCount.allocationCount = node.Count
			storageCount.instanceCount = 1
			storageCountMap[node.Name] = storageCount
		}
	}

	// existingStorage is a map of Rabbits nodes and which storage they have
	existingStorage := make(map[string][]dwsv1alpha7.ClientMountInfo)

	// Read each NnfNodeStorage resource and find the NVMe information for each
	// allocation.
	for nodeName, storageCount := range storageCountMap {
		matchLabels := dwsv1alpha7.MatchingOwner(nnfStorage)
		matchLabels[nnfv1alpha11.AllocationSetLabel] = allocationSetSpec.Name

		listOptions := []client.ListOption{
			matchLabels,
			client.InNamespace(nodeName),
		}

		nnfNodeStorageList := &nnfv1alpha11.NnfNodeStorageList{}
		if err := r.List(ctx, nnfNodeStorageList, listOptions...); err != nil {
			return nil, err
		}

		// Check that the correct number of NnfNodeStorage resources were found for this
		// Rabbit.
		if len(nnfNodeStorageList.Items) != storageCount.instanceCount {
			return nil, dwsv1alpha7.NewResourceError("incorrect number of NnfNodeStorages. found %d. Needed %d.", len(nnfNodeStorageList.Items), storageCount.instanceCount).WithMajor()
		}

		for _, nnfNodeStorage := range nnfNodeStorageList.Items {
			if !nnfNodeStorage.Status.Ready {
				continue
			}
			nnfNodeBlockStorage := &nnfv1alpha11.NnfNodeBlockStorage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nnfNodeStorage.Name,
					Namespace: nnfNodeStorage.Namespace,
				},
			}

			if err := r.Get(ctx, client.ObjectKeyFromObject(nnfNodeBlockStorage), nnfNodeBlockStorage); err != nil {
				return nil, dwsv1alpha7.NewResourceError("unable to get nnfNodeBlockStorage: %v", client.ObjectKeyFromObject(nnfNodeBlockStorage)).WithError(err).WithMajor()
			}

			// Loop through each allocation to pull out the device information and build the
			// mount information
			for i := 0; i < nnfNodeStorage.Spec.Count; i++ {
				mountInfo := dwsv1alpha7.ClientMountInfo{}

				// Set the DeviceReference to the NnfNodeStorage allocation regardless of whether we're mounting on
				// the Rabbit or the compute node. The compute node ClientMount device type will not be set to "reference",
				// so clientmountd will not look at the DeviceReference struct. The DeviceReference information is used by
				// the data movement code to match up mounts between the Rabbit and compute node.
				mountInfo.Device.DeviceReference = &dwsv1alpha7.ClientMountDeviceReference{}
				mountInfo.Device.DeviceReference.ObjectReference.Kind = reflect.TypeOf(nnfv1alpha11.NnfNodeStorage{}).Name()
				mountInfo.Device.DeviceReference.ObjectReference.Name = nnfNodeStorage.Name
				mountInfo.Device.DeviceReference.ObjectReference.Namespace = nnfNodeStorage.Namespace
				mountInfo.Device.DeviceReference.Data = i

				if nnfStorage.Spec.FileSystemType == "raw" {
					mountInfo.Type = "none"
					mountInfo.TargetType = "file"
					mountInfo.Options = "bind"
					mountInfo.SetPermissions = true
				} else {
					mountInfo.TargetType = "directory"
					mountInfo.Type = nnfStorage.Spec.FileSystemType
				}

				// The ClientMount reconciler turns these into the $USERID and $GROUPID command
				// variables, so they must be set even when the mount doesn't set permissions.
				mountInfo.UserID = access.Spec.UserID
				mountInfo.GroupID = access.Spec.GroupID

				// If no ClientReference exists, then the mounts are for the Rabbit nodes. Use references
				// to the NnfNodeStorage resource so the client mounter can access the swordfish objects
				if access.Spec.ClientReference == (corev1.ObjectReference{}) {
					indexMountDir := getIndexMountDir(nnfNodeStorage.Namespace, i)
					mountInfo.MountPath = filepath.Join(access.Spec.MountPathPrefix, indexMountDir)
					mountInfo.Device.Type = dwsv1alpha7.ClientMountDeviceTypeReference
				} else {
					mountInfo.MountPath = access.Spec.MountPath
					mountInfo.Device.Type = dwsv1alpha7.ClientMountDeviceTypeLVM
					mountInfo.Device.LVM = &dwsv1alpha7.ClientMountDeviceLVM{}
					mountInfo.Device.LVM.VolumeGroup = nnfNodeStorage.Status.Allocations[i].VolumeGroup
					mountInfo.Device.LVM.LogicalVolume = nnfNodeStorage.Status.Allocations[i].LogicalVolume
					mountInfo.Device.LVM.DeviceType = dwsv1alpha7.ClientMountLVMDeviceTypeNVMe
					blockAllocationSetIndex := i
					if nnfNodeBlockStorage.Spec.SharedAllocation {
						blockAllocationSetIndex = 0
					}

					for _, nvmeDesc := range nnfNodeBlockStorage.Status.Allocations[blockAllocationSetIndex].Devices {
						mountInfo.Device.LVM.NVMeInfo = append(mountInfo.Device.LVM.NVMeInfo, dwsv1alpha7.ClientMountNVMeDesc{DeviceSerial: nvmeDesc.NQN, NamespaceID: nvmeDesc.NamespaceId})
					}
				}

				existingStorage[nnfNodeStorage.Namespace] = append(existingStorage[nnfNodeStorage.Namespace], mountInfo)
			}
		}
	}

	// storageMapping is a map of clients and a list of mounts to perform. It is initialized
	// with an empty list of mounts for each client
	storageMapping := make(map[string][]dwsv1alpha7.ClientMountInfo)
	for _, client := range clients {
		storageMapping[client] = []dwsv1alpha7.ClientMountInfo{}
	}

	// Loop through each Rabbit node in the existingStorage map, and find a client for
	// each of the allocations. This is done by finding the compute and servers list from
	// the Storage resource.
	for storageName := range existingStorage {
		namespacedName := types.NamespacedName{
			Name:      storageName,
			Namespace: "default",
		}

		storage := &dwsv1alpha7.Storage{}
		err := r.Get(ctx, namespacedName, storage)
		if err != nil {
			return nil, err
		}

		// Build a list of all nodes with access to the storage
		clients := []string{}
		for _, compute := range storage.Status.Access.Computes {
			clients = append(clients, compute.Name)
		}

		for _, server := range storage.Status.Access.Servers {
			clients = append(clients, server.Name)
		}

		// Check if each node in the clients list needs a mount by checking for an entry in
		// the storageMapping map. If it does, pull an allocation off of the existingStorage map
		// entry and add it to the StorageMapping entry.
		for _, client := range clients {
			if _, ok := storageMapping[client]; !ok {
				continue
			}

			if len(existingStorage[storageName]) == 0 {
				return nil, dwsv1alpha7.NewResourceError("").WithUserMessage("invalid matching between clients and storage. Too many clients for storage").WithWLM().WithFatal()
			}

			// If target==all, then the client wants to access all the storage it can see
			switch access.Spec.Target {
			case "all":
				storageMapping[client] = append(storageMapping[client], existingStorage[storageName]...)
				existingStorage[storageName] = []dwsv1alpha7.ClientMountInfo{}
			case "single":
				storageMapping[client] = append(storageMapping[client], existingStorage[storageName][0])
				existingStorage[storageName] = existingStorage[storageName][1:]
			case "shared":
				// Allow storages to be re-used for the shared case
				storageMapping[client] = append(storageMapping[client], existingStorage[storageName][0])
			default:
				return nil, dwsv1alpha7.NewResourceError("invalid target type '%s'", access.Spec.Target).WithFatal()
			}
		}
	}

	return storageMapping, nil
}

type mountReference struct {
	client          string
	allocationIndex int
}

// addNodeStorageEndpoints adds the compute node information to the NnfNodeStorage resource
// so it can make the NVMe namespaces accessible on the compute node. This is done on the rabbit
// by creating StorageGroup resources through swordfish for the correct endpoint.
func (r *NnfAccessReconciler) addBlockStorageAccess(ctx context.Context, access *nnfv1alpha11.NnfAccess, storageMapping map[string][]dwsv1alpha7.ClientMountInfo) error {
	// NnfNodeStorage clientReferences only need to be added for compute nodes. If
	// this nnfAccess is not for compute nodes, then there's no work to do.
	if access.Spec.ClientReference == (corev1.ObjectReference{}) {
		return nil
	}

	nodeStorageMap := make(map[corev1.ObjectReference][]mountReference)

	// Make a map of NnfNodeStorage references that holds a list of which compute nodes
	// access which allocation index.
	for client, storageList := range storageMapping {
		for _, mount := range storageList {
			if mount.Device.DeviceReference == nil {
				continue
			}

			if mount.Device.DeviceReference.ObjectReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfNodeStorage{}).Name() {
				continue
			}

			mountRef := mountReference{
				client:          client,
				allocationIndex: mount.Device.DeviceReference.Data,
			}

			nodeStorageMap[mount.Device.DeviceReference.ObjectReference] = append(nodeStorageMap[mount.Device.DeviceReference.ObjectReference], mountRef)
		}
	}

	// Loop through the NnfNodeBlockStorages and add client access information for each of the
	// computes that need access to an allocation.
	for nodeStorageReference, mountRefList := range nodeStorageMap {
		nnfNodeStorage := &nnfv1alpha11.NnfNodeStorage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeStorageReference.Name,
				Namespace: nodeStorageReference.Namespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(nnfNodeStorage), nnfNodeStorage); err != nil {
			return err
		}

		nnfNodeBlockStorage := &nnfv1alpha11.NnfNodeBlockStorage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nnfNodeStorage.Spec.BlockReference.Name,
				Namespace: nnfNodeStorage.Spec.BlockReference.Namespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(nnfNodeBlockStorage), nnfNodeBlockStorage); err != nil {
			return err
		}

		oldNnfNodeBlockStorage := *nnfNodeBlockStorage.DeepCopy()
		// The clientEndpoints field is an array of each of the allocations on the Rabbit
		// node that holds a list of the endpoints to expose the allocation to. The endpoints
		// are the swordfish endpoints, so 0 is the rabbit, and 1-16 are the computes. Start out
		// by clearing all compute node endpoints from the allocations.
		for i := range nnfNodeBlockStorage.Spec.Allocations {
			nnfNodeBlockStorage.Spec.Allocations[i].Access = []string{nnfNodeBlockStorage.Namespace}
		}

		// Add compute node endpoints for each of the allocations. Increment the compute node
		// index found from the "storage" resource to account for the 0 index being the rabbit
		// in swordfish.
		for _, mountRef := range mountRefList {
			allocationIndex := mountRef.allocationIndex
			if nnfNodeBlockStorage.Spec.SharedAllocation {
				allocationIndex = 0
			}
			// Add the client name to the access list if it's not already there
			if slices.IndexFunc(nnfNodeBlockStorage.Spec.Allocations[allocationIndex].Access, func(n string) bool { return n == mountRef.client }) < 0 {
				nnfNodeBlockStorage.Spec.Allocations[allocationIndex].Access = append(nnfNodeBlockStorage.Spec.Allocations[allocationIndex].Access, mountRef.client)
			}
		}

		if reflect.DeepEqual(oldNnfNodeBlockStorage, *nnfNodeBlockStorage) {
			continue
		}

		if err := r.Update(ctx, nnfNodeBlockStorage); err != nil {
			return err
		}
	}

	return nil
}

func (r *NnfAccessReconciler) getBlockStorageAccessStatus(ctx context.Context, access *nnfv1alpha11.NnfAccess, storageMapping map[string][]dwsv1alpha7.ClientMountInfo) (bool, error) {
	// NnfNodeStorage clientReferences only need to be checked for compute nodes. If
	// this nnfAccess is not for compute nodes, then there's no work to do.
	if access.Spec.ClientReference == (corev1.ObjectReference{}) {
		return true, nil
	}

	nodeStorageMap := make(map[corev1.ObjectReference][]mountReference)

	// Make a map of NnfNodeStorage references that were mounted by this
	// nnfAccess
	for client, storageList := range storageMapping {
		for _, mount := range storageList {
			if mount.Device.DeviceReference == nil {
				continue
			}

			if mount.Device.DeviceReference.ObjectReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfNodeStorage{}).Name() {
				continue
			}

			mountRef := mountReference{
				client:          client,
				allocationIndex: mount.Device.DeviceReference.Data,
			}

			nodeStorageMap[mount.Device.DeviceReference.ObjectReference] = append(nodeStorageMap[mount.Device.DeviceReference.ObjectReference], mountRef)

		}
	}

	nnfNodeBlockStorages := []nnfv1alpha11.NnfNodeBlockStorage{}

	for nodeStorageReference := range nodeStorageMap {
		nnfNodeStorage := &nnfv1alpha11.NnfNodeStorage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodeStorageReference.Name,
				Namespace: nodeStorageReference.Namespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(nnfNodeStorage), nnfNodeStorage); err != nil {
			return false, err
		}

		nnfNodeBlockStorage := &nnfv1alpha11.NnfNodeBlockStorage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nnfNodeStorage.Spec.BlockReference.Name,
				Namespace: nnfNodeStorage.Spec.BlockReference.Namespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(nnfNodeBlockStorage), nnfNodeBlockStorage); err != nil {
			return false, err
		}

		nnfNodeBlockStorages = append(nnfNodeBlockStorages, *nnfNodeBlockStorage)
	}

	for _, nnfNodeBlockStorage := range nnfNodeBlockStorages {
		if nnfNodeBlockStorage.Status.Error != nil {
			return false, dwsv1alpha7.NewResourceError("Node: %s", nnfNodeBlockStorage.GetNamespace()).WithError(nnfNodeBlockStorage.Status.Error)
		}
	}

	for _, nnfNodeBlockStorage := range nnfNodeBlockStorages {
		storage := &dwsv1alpha7.Storage{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nnfNodeBlockStorage.GetNamespace(),
				Namespace: corev1.NamespaceDefault,
			},
		}

		// If we're ignoring offline Computes, then get the Storage resource once here so it can be
		// used later
		if access.Spec.IgnoreOfflineComputes {
			if err := r.Get(ctx, client.ObjectKeyFromObject(storage), storage); err != nil {
				return false, err
			}
		}

		for allocationIndex, allocation := range nnfNodeBlockStorage.Spec.Allocations {
			// Check that all of the StorageGroups we've requested have been created
			for _, nodeName := range allocation.Access {
				blockAccess, exists := nnfNodeBlockStorage.Status.Allocations[allocationIndex].Accesses[nodeName]
				if access.Spec.IgnoreOfflineComputes {
					computeOffline := false
					for _, compute := range storage.Status.Access.Computes {
						if compute.Name != nodeName {
							continue
						}

						if compute.Status == dwsv1alpha7.OfflineStatus || compute.Status == dwsv1alpha7.FencedStatus {
							computeOffline = true
							break
						}
					}

					// If the compute is offline or fenced, don't check its status
					if computeOffline {
						continue
					}
				}

				// if the map entry doesn't exist in the status section for this node yet, then keep waiting
				if !exists {
					return false, nil
				}

				// Check that the storage group has been created
				if blockAccess.StorageGroupId == "" {
					return false, nil
				}
			}

			// Check that there aren't any extra StorageGroups present
			for statusNodeName := range nnfNodeBlockStorage.Status.Allocations[allocationIndex].Accesses {
				found := false
				for _, specNodeName := range allocation.Access {
					if specNodeName == statusNodeName {
						found = true
						break
					}
				}

				if found {
					continue
				}

				if access.Spec.IgnoreOfflineComputes {
					computeOffline := false
					for _, compute := range storage.Status.Access.Computes {
						if compute.Name != statusNodeName {
							continue
						}

						if compute.Status == dwsv1alpha7.OfflineStatus || compute.Status == dwsv1alpha7.FencedStatus {
							computeOffline = true
							break
						}
					}

					// If the compute is offline or fenced, don't check its status
					if computeOffline {
						continue
					}
				}

				return false, nil
			}
		}
	}

	return true, nil
}

// removeNodeStorageEndpoints modifies the NnfNodeStorage resources to remove the client endpoints for the
// compute nodes that had mounted the storage. This causes NnfNodeStorage to remove the StorageGroups for
// those compute nodes and remove access to the NVMe namespaces from the computes.
func (r *NnfAccessReconciler) removeBlockStorageAccess(ctx context.Context, access *nnfv1alpha11.NnfAccess, storageMapping map[string][]dwsv1alpha7.ClientMountInfo) error {
	// NnfNodeStorage clientReferences only need to be removed for compute nodes. If
	// this nnfAccess is not for compute nodes, then there's no work to do.
	if access.Spec.ClientReference == (corev1.ObjectReference{}) {
		return nil
	}

	nodeBlockStorageMap := make(map[corev1.ObjectReference]bool)

	// Make a map of NnfNodeStorage references that were mounted by this
	// nnfAccess
	for _, storageList := range storageMapping {
		for _, mount := range storageList {
			if mount.Device.DeviceReference == nil {
				continue
			}

			if mount.Device.DeviceReference.ObjectReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfNodeStorage{}).Name() {
				continue
			}

			nodeBlockStorageMap[mount.Device.DeviceReference.ObjectReference] = true
		}
	}

	// Update each of the NnfNodeBlockStorage resources to remove the access that
	// was added earlier. Leave the first entry since that corresponds to the
	// rabbit node.
	for nodeBlockStorageReference := range nodeBlockStorageMap {
		namespacedName := types.NamespacedName{
			Name:      nodeBlockStorageReference.Name,
			Namespace: nodeBlockStorageReference.Namespace,
		}

		nnfNodeBlockStorage := &nnfv1alpha11.NnfNodeBlockStorage{}
		err := r.Get(ctx, namespacedName, nnfNodeBlockStorage)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}

		oldNnfNodeBlockStorage := *nnfNodeBlockStorage.DeepCopy()

		for i := range nnfNodeBlockStorage.Spec.Allocations {
			nnfNodeBlockStorage.Spec.Allocations[i].Access = nnfNodeBlockStorage.Spec.Allocations[i].Access[:1]
		}
		if reflect.DeepEqual(oldNnfNodeBlockStorage, *nnfNodeBlockStorage) {
			continue
		}

		err = r.Update(ctx, nnfNodeBlockStorage)
		if err != nil {
			return err
		}
	}

	return nil
}

// manageClientMounts creates or updates the ClientMount resources based on the information in the storageMapping map.
func (r *NnfAccessReconciler) manageClientMounts(ctx context.Context, access *nnfv1alpha11.NnfAccess, storageMapping map[string][]dwsv1alpha7.ClientMountInfo) error {
	log := r.Log.WithValues("NnfAccess", client.ObjectKeyFromObject(access))

	if !access.Spec.MakeClientMounts {
		return nil
	}

	if access.Spec.StorageReference.Kind != reflect.TypeOf(nnfv1alpha11.NnfStorage{}).Name() {
		return dwsv1alpha7.NewResourceError("invalid StorageReference kind %s", access.Spec.StorageReference.Kind).WithFatal()
	}

	nnfStorage := &nnfv1alpha11.NnfStorage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      access.Spec.StorageReference.Name,
			Namespace: access.Spec.StorageReference.Namespace,
		},
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(nnfStorage), nnfStorage); err != nil {
		return dwsv1alpha7.NewResourceError("could not get NnfStorage %v", client.ObjectKeyFromObject(nnfStorage)).WithError(err).WithMajor()
	}

	// The targetIndex is the directive index of the NnfStorage. This is needed in clientmountd because
	// some blockdevice/filesystem names (e.g., lvm volume group) are generated with the directive index.
	// The directive index of the NnfAccess/ClientMount might be different from the NnfStorage during
	// data movement mounts, persistent storage mounts, and user container mounts.
	targetIndex := getDirectiveIndexLabel(nnfStorage)

	g := new(errgroup.Group)

	for clientName, storageList := range storageMapping {
		clientName := clientName
		storageList := storageList

		// Start a goroutine for each ClientMount to create
		g.Go(func() error {
			clientMount := &dwsv1alpha7.ClientMount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clientMountName(access),
					Namespace: clientName,
				},
			}
			result, err := ctrl.CreateOrUpdate(ctx, r.Client, clientMount,
				func() error {
					dwsv1alpha7.InheritParentLabels(clientMount, access)
					dwsv1alpha7.AddOwnerLabels(clientMount, access)
					setTargetDirectiveIndexLabel(clientMount, targetIndex)
					setTargetOwnerUIDLabel(clientMount, string(nnfStorage.GetUID()))

					clientMount.Spec.Node = clientName
					clientMount.Spec.DesiredState = dwsv1alpha7.ClientMountState(access.Spec.DesiredState)
					clientMount.Spec.Mounts = storageList

					return nil
				})

			namespacedName := client.ObjectKeyFromObject(clientMount).String()
			if err != nil {
				// Absorb conflict and already-exists errors - they're recoverable through reconciler retry
				if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
					return nil
				}
				log.Error(err, "failed to create or update ClientMount", "name", namespacedName)
				return err
			}
			if result == controllerutil.OperationResultCreated {
				log.Info("Created ClientMount", "name", namespacedName)
			} else if result == controllerutil.OperationResultNone {
				// no change
			} else {
				log.Info("Updated ClientMount", "name", namespacedName)
			}
			return err
		})
	}

	// Wait for the goroutines to finish and return the first error
	return g.Wait()
}

// getClientMountStatus aggregates the status from all the ClientMount resources.
func (r *NnfAccessReconciler) getClientMountStatus(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientList []string, view *accessSystemView) (bool, error) {
	log := r.Log.WithValues("NnfAccess", client.ObjectKeyFromObject(access))

	if !access.Spec.MakeClientMounts {
		return true, nil
	}

	clientMountList := &dwsv1alpha7.ClientMountList{}
	matchLabels := dwsv1alpha7.MatchingOwner(access)

	listOptions := []client.ListOption{
		matchLabels,
	}

	if err := r.List(ctx, clientMountList, listOptions...); err != nil {
		return false, dwsv1alpha7.NewResourceError("could not list ClientMounts").WithError(err)
	}

	// make a map with empty data of the client names to allow easy searching
	clientNameMap := map[string]struct{}{}
	for _, clientName := range clientList {
		clientNameMap[clientName] = struct{}{}
	}

	clientMounts := []dwsv1alpha7.ClientMount{}
	for _, clientMount := range clientMountList.Items {
		if _, exists := clientNameMap[clientMount.GetNamespace()]; exists {
			clientMounts = append(clientMounts, clientMount)
		}
	}

	// During unmount, drop the ClientMounts on offline and fenced computes before any of the
	// checks below, so a compute that stopped responding cannot hold up cleanup on the healthy
	// nodes, whether or not clientmountd ever reconciled its ClientMount.
	pendingClientMounts := clientMounts
	fencedNodes := []string{}
	offlineNodes := []string{}
	if access.Spec.DesiredState == "unmounted" {
		var err error
		pendingClientMounts, fencedNodes, offlineNodes, err = r.dropOfflineClientMounts(ctx, access, clientMounts, view)
		if err != nil {
			return false, err
		}
	}

	// Surface any error the pending ClientMounts carry before checking readiness. A ClientMount
	// that has not picked up the new desiredState yet still carries its previous-phase error.
	for _, clientMount := range pendingClientMounts {
		if clientMount.Status.Error != nil && clientMountAtState(&clientMount, access.Status.State) {
			return false, dwsv1alpha7.NewResourceError("Node: %s", clientMount.GetNamespace()).WithError(clientMount.Status.Error)
		}
	}

	childTimeoutString := os.Getenv("NNF_CHILD_RESOURCE_TIMEOUT_SECONDS")
	if len(childTimeoutString) > 0 {
		childTimeout, err := strconv.Atoi(childTimeoutString)
		if err != nil {
			log.Info("Error: Invalid NNF_CHILD_RESOURCE_TIMEOUT_SECONDS. Defaulting to 300 seconds", "value", childTimeoutString)
			childTimeout = 300
		}

		timedOut, waiting := unclaimedPastTimeout(pendingClientMounts, time.Duration(childTimeout)*time.Second, time.Now())
		if len(timedOut) > 0 {
			return false, dwsv1alpha7.NewResourceError("%s: ClientMount has not been reconciled after %d seconds", nodesForError(timedOut), childTimeout).WithMajor()
		}

		if waiting {
			return false, nil
		}
	}

	// Check whether the clientmounts have finished mounting/unmounting
	allMountsReady := true
	uninitialized := []string{}
	for _, clientMount := range pendingClientMounts {
		// clientmountd sizes status.mounts to spec.mounts on its first reconcile.
		if len(clientMount.Status.Mounts) != len(clientMount.Spec.Mounts) {
			uninitialized = append(uninitialized, clientMount.GetNamespace())
			allMountsReady = false
			continue
		}

		for _, mount := range clientMount.Status.Mounts {
			if string(mount.State) != access.Status.State || !mount.Ready {
				allMountsReady = false
				break
			}
		}
	}

	// Every ClientMount passes through this state during a normal mount, so it is only worth
	// a log line during unmount. With the child timeout set, a ClientMount clientmountd has
	// never claimed is held by that loop instead, so this names only ClientMounts whose
	// spec.mounts was rewritten after their status was sized.
	if len(uninitialized) > 0 && access.Spec.DesiredState == "unmounted" {
		log.Info("waiting for ClientMount status to be initialized", "nodes", uninitialized)
	}

	if !allMountsReady {
		// Only while the healthy computes are still unmounting; once they finish, the fenced
		// error is reported by reconcile and requeued indefinitely.
		if len(fencedNodes) > 0 {
			log.Info("skipping fenced computes during unmount", "nodes", fencedNodes)
		}

		if len(offlineNodes) > 0 {
			log.Info("ignoring ClientMounts from offline computes during unmount", "nodes", offlineNodes)
		}

		return false, nil
	}

	if len(clientMounts) != len(clientList) {
		if access.GetDeletionTimestamp().IsZero() {
			log.Info("unexpected number of ClientMounts", "found", len(clientMounts), "expected", len(clientList))

			// During unmount, if all missing ClientMounts are from fenced computes, proceed.
			// Reconcile will detect the fenced computes and report the error after unmount.
			if access.Spec.DesiredState == "unmounted" {
				fencedComputes, err := r.getFencedComputes(ctx, access, clientList, clientMounts, view)
				if err != nil {
					return false, err
				} else if len(fencedComputes) > 0 && len(fencedComputes) == len(clientList)-len(clientMounts) {
					log.Info("all missing ClientMounts are from fenced computes, proceeding with unmount", "fencedComputes", fencedComputes)
					return true, nil
				}
			}
		}
		return false, nil
	}
	return true, nil
}

func clientMountName(access *nnfv1alpha11.NnfAccess) string {
	return access.Namespace + "-" + access.Name
}

// timedOut holds the nodes whose ClientMount has no finalizer and is older than timeout.
// waiting is true when any other ClientMount still has no finalizer.
func unclaimedPastTimeout(clientMounts []dwsv1alpha7.ClientMount, timeout time.Duration, now time.Time) (timedOut []string, waiting bool) {
	for _, clientMount := range clientMounts {
		// check if the finalizer has been added by the controller on the Rabbit
		if len(clientMount.GetFinalizers()) > 0 {
			continue
		}

		if clientMount.GetCreationTimestamp().Add(timeout).Before(now) {
			timedOut = append(timedOut, clientMount.GetNamespace())
		} else {
			waiting = true
		}
	}

	return timedOut, waiting
}

// nodesForError keeps the single-node form that existing errors use.
func nodesForError(names []string) string {
	// A Computes resource can list a name twice.
	unique := []string{}
	seen := map[string]struct{}{}
	for _, name := range names {
		if _, duplicate := seen[name]; duplicate || name == "" {
			continue
		}
		seen[name] = struct{}{}
		unique = append(unique, name)
	}

	// Nothing stops a Computes resource from listing an empty name.
	if len(unique) == 0 {
		return "Node: (no name)"
	}

	if len(unique) == 1 {
		return "Node: " + unique[0]
	}

	return fmt.Sprintf("Nodes: %s (%d)", helpers.FoldHostnames(unique, maxFoldedRanges), len(unique))
}

// clientMountAtState reports whether clientmountd has acknowledged the given desiredState on
// every mount. clientmountd sets mounts[].state to the desired state and clears status.error in
// the same status update, so an error seen alongside the new state belongs to that state.
func clientMountAtState(clientMount *dwsv1alpha7.ClientMount, state string) bool {
	if len(clientMount.Status.Mounts) != len(clientMount.Spec.Mounts) {
		return false
	}

	for _, mount := range clientMount.Status.Mounts {
		if string(mount.State) != state {
			return false
		}
	}

	return true
}

// dropOfflineClientMounts returns the ClientMounts whose compute is neither offline nor fenced,
// along with the names of the fenced and offline computes that were dropped.
// Any error a dropped ClientMount carries is dropped with it. The file system won't be remounted
// if the compute comes back since spec.desiredState is "unmounted". Reconcile detects fenced
// computes and reports the error after unmount completes.
// The error names every compute that could not be checked, since none of them is assumed offline.
func (r *NnfAccessReconciler) dropOfflineClientMounts(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientMounts []dwsv1alpha7.ClientMount, view *accessSystemView) ([]dwsv1alpha7.ClientMount, []string, []string, error) {
	pending := []dwsv1alpha7.ClientMount{}
	fencedNodes := []string{}
	offlineNodes := []string{}
	failures := &lookupFailures{}
	for _, clientMount := range clientMounts {
		offline, fenced, err := r.checkOfflineOrFencedCompute(ctx, access, &clientMount, view, failures)
		if err != nil {
			return nil, nil, nil, err
		}

		if fenced {
			fencedNodes = append(fencedNodes, clientMount.GetNamespace())
			continue
		}

		if offline {
			offlineNodes = append(offlineNodes, clientMount.GetNamespace())
			continue
		}

		pending = append(pending, clientMount)
	}

	if lookupErr := failures.resourceError(); lookupErr != nil {
		return nil, nil, nil, lookupErr
	}

	return pending, fencedNodes, offlineNodes, nil
}

// removeOfflineClientMounts deletes the NnfClientMount finalizer from any ClientMounts that
// have a Compute node marked as "Offline" in the Storage resource
func (r *NnfAccessReconciler) removeOfflineClientMounts(ctx context.Context, nnfAccess *nnfv1alpha11.NnfAccess, view *accessSystemView) error {
	log := r.Log.WithValues("NnfAccess", client.ObjectKeyFromObject(nnfAccess))

	if !nnfAccess.Spec.MakeClientMounts {
		return nil
	}

	// Optional timeout before starting to remove the finalizers
	deletionTimeoutString := os.Getenv("NNF_CHILD_DELETION_TIMEOUT_SECONDS")
	if len(deletionTimeoutString) > 0 {
		childTimeout, err := strconv.Atoi(deletionTimeoutString)
		if err != nil {
			log.Info("Error: Invalid NNF_CHILD_DELETION_TIMEOUT_SECONDS. Defaulting to 300 seconds", "value", deletionTimeoutString)
			childTimeout = 300
		}

		// Don't check for offline computes until after the timeout has elapsed
		if nnfAccess.GetDeletionTimestamp().Add(time.Duration(time.Duration(childTimeout) * time.Second)).After(time.Now()) {
			return nil
		}
	}

	// Find all ClientMounts owned by the NnfAccess
	clientMountList := &dwsv1alpha7.ClientMountList{}
	matchLabels := dwsv1alpha7.MatchingOwner(nnfAccess)

	listOptions := []client.ListOption{
		matchLabels,
	}

	if err := r.List(ctx, clientMountList, listOptions...); err != nil {
		return dwsv1alpha7.NewResourceError("could not list ClientMounts").WithError(err)
	}

	// For each ClientMount, check whether the Compute node is marked as "Offline". If it is,
	// remove the NnfClientMount finalizer and update the resource
	failures := &lookupFailures{}
	for _, clientMount := range clientMountList.Items {
		offline, _, err := r.checkOfflineOrFencedCompute(ctx, nnfAccess, &clientMount, view, failures)
		if err != nil {
			return err
		}

		if !offline {
			continue
		}

		log.Info("removing finalizer from offline compute node", "node name", clientMount.GetNamespace())

		// Remove the finalizer from the ClientMount since the compute node is offline
		controllerutil.RemoveFinalizer(&clientMount, finalizerNnfClientMount)
		if err := r.Update(ctx, &clientMount); err != nil {
			if !apierrors.IsConflict(err) {
				return dwsv1alpha7.NewResourceError("could not update ClientMount to remove finalizer for offline compute: %v", client.ObjectKeyFromObject(&clientMount)).WithError(err)
			}
		}
	}

	// Reported last, so a compute that could not be checked does not hold up the offline ones.
	if lookupErr := failures.resourceError(); lookupErr != nil {
		return lookupErr
	}

	return nil
}

// checkOfflineOrFencedCompute finds the Storage resource for the Rabbit physically attached to the clientMount's
// compute node, and checks whether the compute node is marked as "Offline" or "Fenced".
// It also checks the SystemStatus resource to see if the compute node is marked as Disabled.
// Returns (offline, fenced, error) where offline indicates the node is offline/disabled/fenced,
// and fenced specifically indicates a STONITH fence event occurred.
// A compute that could not be checked is added to failures and returned as neither.
func (r *NnfAccessReconciler) checkOfflineOrFencedCompute(ctx context.Context, nnfAccess *nnfv1alpha11.NnfAccess, clientMount *dwsv1alpha7.ClientMount, view *accessSystemView, failures *lookupFailures) (bool, bool, error) {
	if nnfAccess.Spec.ClientReference == (corev1.ObjectReference{}) {
		return false, false, nil
	}

	computeName := clientMount.GetNamespace()

	// Find the name of the Rabbit attached to the compute node
	rabbitName, found, err := r.getRabbitFromClientMount(ctx, clientMount, view)
	if err != nil {
		return false, false, err
	}

	if found {
		// Get the Storage resource for the Rabbit
		// The Storage controller syncs compute node status from NnfNode.Status.Servers to Storage.Status.Access.Computes
		// This includes marking fenced compute nodes
		storage, err := view.storageForRabbit(ctx, rabbitName)
		if err != nil {
			failures.addStorageUnreadable(rabbitName, err, computeName)
			return false, false, nil
		}

		// Check the status of the compute node in the Storage resource to determine if it's offline or fenced
		for _, compute := range storage.Status.Access.Computes {
			if compute.Name == computeName {
				if compute.Status == dwsv1alpha7.FencedStatus {
					return true, true, nil // offline=true, fenced=true
				}
				if compute.Status == dwsv1alpha7.OfflineStatus {
					return true, false, nil // offline=true, fenced=false
				}
				break
			}
		}
	} else if external, _ := view.isExternalCompute(ctx, computeName); !external {
		// Only an external compute has no Rabbit, and so no Storage that describes it.
		failures.notListed = append(failures.notListed, computeName)
		return false, false, nil
	}

	// Don't rely on the SystemStatus existing. If it's not there, the compute node isn't offline
	if view.computeDisabled(ctx, computeName) {
		return true, false, nil // offline=true (disabled), fenced=false
	}

	return false, false, nil
}

// getFencedComputes returns a list of compute nodes that are fenced (i.e., don't have ClientMounts created).
// It compares the expected client list with the actual ClientMounts and checks if missing clients are fenced.
func (r *NnfAccessReconciler) getFencedComputes(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientList []string, clientMounts []dwsv1alpha7.ClientMount, view *accessSystemView) ([]string, error) {
	// Only check for computes NnfAccess (not servers)
	if access.Spec.ClientReference == (corev1.ObjectReference{}) {
		return nil, nil
	}

	// Build a set of clients that have ClientMounts
	clientsWithMounts := make(map[string]struct{})
	for _, cm := range clientMounts {
		clientsWithMounts[cm.GetNamespace()] = struct{}{}
	}

	// Find clients that don't have ClientMounts
	missingClients := []string{}
	for _, client := range clientList {
		if _, exists := clientsWithMounts[client]; !exists {
			missingClients = append(missingClients, client)
		}
	}

	if len(missingClients) == 0 {
		return nil, nil
	}

	// For each missing client, check if it's fenced by looking at the Storage resource
	fencedComputes := []string{}
	failures := &lookupFailures{}
	for _, computeName := range missingClients {
		rabbitName, found, err := view.rabbitForCompute(ctx, computeName)
		if err != nil {
			return nil, err
		}

		if !found {
			// An external compute has no Rabbit, so it cannot be fenced.
			if external, _ := view.isExternalCompute(ctx, computeName); !external {
				failures.notListed = append(failures.notListed, computeName)
			}
			continue
		}

		storage, err := view.storageForRabbit(ctx, rabbitName)
		if err != nil {
			failures.addStorageUnreadable(rabbitName, err, computeName)
			continue
		}

		// Check the status of the compute node in the Storage resource
		for _, compute := range storage.Status.Access.Computes {
			if compute.Name == computeName {
				if compute.Status == dwsv1alpha7.FencedStatus {
					fencedComputes = append(fencedComputes, computeName)
				}
				break
			}
		}
	}

	// A compute that could not be checked would leave the caller waiting on it forever.
	if lookupErr := failures.resourceError(); lookupErr != nil {
		return nil, lookupErr
	}

	return fencedComputes, nil
}

// lookupFailures collects the computes that could not be checked for fencing.
type lookupFailures struct {
	notListed         []string
	storageUnreadable []string
	storageErrs       map[string]error
}

func (f *lookupFailures) addStorageUnreadable(rabbit string, err error, computes ...string) {
	f.storageUnreadable = append(f.storageUnreadable, computes...)
	if f.storageErrs == nil {
		f.storageErrs = map[string]error{}
	}
	f.storageErrs[rabbit] = err
}

// resourceError names the computes, or returns nil. Only the debug message names the Rabbits
// and why their Storage could not be read.
func (f *lookupFailures) resourceError() *dwsv1alpha7.ResourceErrorInfo {
	userMessages := []string{}
	debugMessages := []string{}
	if len(f.notListed) > 0 {
		message := nodesForError(f.notListed) + ": compute is not listed in SystemConfiguration"
		userMessages = append(userMessages, message)
		debugMessages = append(debugMessages, message)
	}

	if len(f.storageUnreadable) > 0 {
		message := nodesForError(f.storageUnreadable) + ": could not get the Storage for the compute's Rabbit"
		userMessages = append(userMessages, message)
		debugMessages = append(debugMessages, fmt.Sprintf("%s (%s)", message, f.storageCauses()))
	}

	if len(userMessages) == 0 {
		return nil
	}

	// The workflow shows only the user message, so it has to name the computes too.
	return dwsv1alpha7.NewResourceError("%s", strings.Join(debugMessages, "; ")).WithUserMessage("%s", strings.Join(userMessages, "; ")).WithMajor()
}

func (f *lookupFailures) storageCauses() string {
	rabbits := make([]string, 0, len(f.storageErrs))
	for rabbit := range f.storageErrs {
		rabbits = append(rabbits, rabbit)
	}
	slices.Sort(rabbits)

	causes := []string{}
	for i, rabbit := range rabbits {
		if i == maxStorageCauses {
			causes = append(causes, fmt.Sprintf("and %d more", len(rabbits)-i))
			break
		}
		causes = append(causes, fmt.Sprintf("%s: %v", rabbit, f.storageErrs[rabbit]))
	}

	return strings.Join(causes, "; ")
}

// detectFencedComputes checks if any computes associated with this access have been fenced.
// Unlike getFencedComputes (which only checks missing ClientMounts), this checks ALL computes
// in the client list against the Storage resource. This is used after unmount completes to
// record a fence error on the workflow. lookupErr names the computes that could not be checked.
func (r *NnfAccessReconciler) detectFencedComputes(ctx context.Context, access *nnfv1alpha11.NnfAccess, clientList []string, view *accessSystemView) (fenceErr *dwsv1alpha7.ResourceErrorInfo, lookupErr *dwsv1alpha7.ResourceErrorInfo) {
	// Only check for compute NnfAccess (not servers)
	if access.Spec.ClientReference == (corev1.ObjectReference{}) {
		return nil, nil
	}

	failures := &lookupFailures{}

	// Group computes by Rabbit to minimize Storage lookups
	rabbitComputes := make(map[string][]string)
	for _, computeName := range clientList {
		rabbitName, found, err := view.rabbitForCompute(ctx, computeName)
		if err != nil {
			return nil, dwsv1alpha7.NewResourceError("could not find the Rabbits for the computes").WithError(err).WithMajor().
				WithUserMessage("unable to read the SystemConfiguration to check the compute nodes")
		}

		if !found {
			// An external compute has no Rabbit, so it cannot be fenced.
			if external, _ := view.isExternalCompute(ctx, computeName); !external {
				failures.notListed = append(failures.notListed, computeName)
			}
			continue
		}

		rabbitComputes[rabbitName] = append(rabbitComputes[rabbitName], computeName)
	}

	fencedComputes := []string{}
	for rabbitName, computes := range rabbitComputes {
		storage, err := view.storageForRabbit(ctx, rabbitName)
		if err != nil {
			failures.addStorageUnreadable(rabbitName, err, computes...)
			continue
		}

		for _, computeName := range computes {
			for _, compute := range storage.Status.Access.Computes {
				if compute.Name == computeName && compute.Status == dwsv1alpha7.FencedStatus {
					fencedComputes = append(fencedComputes, computeName)
					break
				}
			}
		}
	}

	lookupErr = failures.resourceError()

	if len(fencedComputes) == 0 {
		return nil, lookupErr
	}

	fenceErr = dwsv1alpha7.NewResourceError("compute nodes have been fenced: %v", fencedComputes).
		WithFatal().
		WithUserMessage("Workflow failed: compute nodes %v were fenced during the job", fencedComputes)

	return fenceErr, lookupErr
}

// getRabbitFromClientMount finds the name of the Rabbit that is physically connected to the ClientMount's
// compute node. found is false, with no Rabbit name, when no Rabbit lists the compute.
func (r *NnfAccessReconciler) getRabbitFromClientMount(ctx context.Context, clientMount *dwsv1alpha7.ClientMount, view *accessSystemView) (rabbitName string, found bool, err error) {
	// If the ClientMount has a block device reference that points to an NnNodeStorage, use the namespace of the NnfNodeStorage
	// as the Rabbit name
	if clientMount.Spec.Mounts[0].Device.DeviceReference.ObjectReference.Kind == reflect.TypeOf(nnfv1alpha11.NnfNodeStorage{}).Name() {
		return clientMount.Spec.Mounts[0].Device.DeviceReference.ObjectReference.Namespace, true, nil
	}

	return view.rabbitForCompute(ctx, clientMount.GetNamespace())
}

// For rabbit mounts, use unique index mount directories that consist of <namespace>-<index>.  These
// unique directories guard against potential data loss when doing copy out data movement
// operations. Having the namespace (rabbit name) included in the mount path ensures that these
// individual compute mount points are unique.
//
// Ex:
//
//	/mnt/nnf/7b5dda61-9d91-4b50-a0d3-f863d0aac25b-0/rabbit-node-1-0
//	/mnt/nnf/7b5dda61-9d91-4b50-a0d3-f863d0aac25b-0/rabbit-node-2-0
//
// If you did not include the namespace, then the paths would be:
//
//	/mnt/nnf/7b5dda61-9d91-4b50-a0d3-f863d0aac25b-0/0
//	/mnt/nnf/7b5dda61-9d91-4b50-a0d3-f863d0aac25b-0/0
//
// When data movement copies the MountPathPrefix to global lustre, then the contents of these
// directories are merged together and data loss can occur if the contents do not have
// unique filenames.
func getIndexMountDir(namespace string, index int) string {
	return fmt.Sprintf("%s-%s", namespace, strconv.Itoa(index))
}

// ComputesEnqueueRequests triggers on a Computes resource. It finds any NnfAccess resources with the
// same owner as the Computes resource and adds them to the Request list.
func (r *NnfAccessReconciler) ComputesEnqueueRequests(ctx context.Context, o client.Object) []reconcile.Request {
	log := r.Log.WithValues("Computes", "Enqueue")

	requests := []reconcile.Request{}

	// Ensure the storage resource is updated with the latest NNF Node resource status
	computes := &dwsv1alpha7.Computes{
		ObjectMeta: metav1.ObjectMeta{
			Name:      o.GetName(),
			Namespace: o.GetNamespace(),
		},
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(computes), computes); err != nil {
		return requests
	}

	labels := computes.GetLabels()
	if labels == nil {
		return []reconcile.Request{}
	}

	ownerName, exists := labels[dwsv1alpha7.OwnerNameLabel]
	if !exists {
		return []reconcile.Request{}
	}

	ownerNamespace, exists := labels[dwsv1alpha7.OwnerNamespaceLabel]
	if !exists {
		return []reconcile.Request{}
	}

	ownerKind, exists := labels[dwsv1alpha7.OwnerKindLabel]
	if !exists {
		return []reconcile.Request{}
	}

	// Find all the NnfAccess resource with the same owner as the Computes resource
	listOptions := []client.ListOption{
		client.MatchingLabels(map[string]string{
			dwsv1alpha7.OwnerKindLabel:      ownerKind,
			dwsv1alpha7.OwnerNameLabel:      ownerName,
			dwsv1alpha7.OwnerNamespaceLabel: ownerNamespace,
		}),
	}

	nnfAccessList := &nnfv1alpha11.NnfAccessList{}
	if err := r.List(context.TODO(), nnfAccessList, listOptions...); err != nil {
		log.Info("Could not list NnfAccesses", "error", err)
		return requests
	}

	for _, nnfAccess := range nnfAccessList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: nnfAccess.GetName(), Namespace: nnfAccess.GetNamespace()}})
	}

	return requests
}

// NnfStorageEnqueueRequests triggers on an NnfStorage resource. It finds any NnfAccess resources
// with the same owner as the NnfStorage resource and adds them to the Request list. Only an
// NnfSystemStorage mutates an NnfStorage after creation, so same-owner matching is sufficient;
// accesses with a different owner than their referenced storage (data movement, persistent
// storage) poll via RequeueAfter while unfinished.
func (r *NnfAccessReconciler) NnfStorageEnqueueRequests(ctx context.Context, o client.Object) []reconcile.Request {
	log := r.Log.WithValues("NnfStorage", "Enqueue")

	requests := []reconcile.Request{}

	labels := o.GetLabels()
	if labels == nil {
		return requests
	}

	ownerName, exists := labels[dwsv1alpha7.OwnerNameLabel]
	if !exists {
		return requests
	}

	ownerNamespace, exists := labels[dwsv1alpha7.OwnerNamespaceLabel]
	if !exists {
		return requests
	}

	ownerKind, exists := labels[dwsv1alpha7.OwnerKindLabel]
	if !exists {
		return requests
	}

	// Find all the NnfAccess resources with the same owner as the NnfStorage resource.
	listOptions := []client.ListOption{
		client.MatchingLabels(map[string]string{
			dwsv1alpha7.OwnerKindLabel:      ownerKind,
			dwsv1alpha7.OwnerNameLabel:      ownerName,
			dwsv1alpha7.OwnerNamespaceLabel: ownerNamespace,
		}),
	}

	nnfAccessList := &nnfv1alpha11.NnfAccessList{}
	if err := r.List(ctx, nnfAccessList, listOptions...); err != nil {
		log.Info("Could not list NnfAccesses", "error", err)
		return requests
	}

	for _, nnfAccess := range nnfAccessList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: nnfAccess.GetName(), Namespace: nnfAccess.GetNamespace()}})
	}

	return requests
}

func (r *NnfAccessReconciler) getChildObjects() []dwsv1alpha7.ObjectList {
	return []dwsv1alpha7.ObjectList{
		&dwsv1alpha7.ClientMountList{},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *NnfAccessReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// NOTE: The NNF Access controller also depends on NNF Node Storage status as part of its
	// reconcile sequence. There is not a very good way to translate from an NNF Node Storage
	// to the associated NNF Access, so the Reconciler instead requeues until the necessary
	// resource state is observed. NNF Storage updates are translated to NNF Access resources
	// through their shared owner labels.

	maxReconciles := runtime.GOMAXPROCS(0)
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxReconciles}).
		For(&nnfv1alpha11.NnfAccess{}).
		Watches(&dwsv1alpha7.Computes{}, handler.EnqueueRequestsFromMapFunc(r.ComputesEnqueueRequests)).
		Watches(&nnfv1alpha11.NnfStorage{}, handler.EnqueueRequestsFromMapFunc(r.NnfStorageEnqueueRequests)).
		Watches(&dwsv1alpha7.ClientMount{}, handler.EnqueueRequestsFromMapFunc(dwsv1alpha7.OwnerLabelMapFunc)).
		Complete(r)
}
