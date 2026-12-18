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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dwsv1alpha7 "github.com/DataWorkflowServices/dws/api/v1alpha7"
)

// accessSystemView caches system reads for one reconcile pass. It is not safe for concurrent use.
type accessSystemView struct {
	reader client.Reader

	systemConfigurationLoaded bool
	systemConfigurationErr    error
	rabbits                   map[string]string
	externalComputes          map[string]struct{}

	storages    map[string]*dwsv1alpha7.Storage
	storageErrs map[string]error

	systemStatusLoaded bool
	systemStatus       *dwsv1alpha7.SystemStatus
}

func newAccessSystemView(reader client.Reader) *accessSystemView {
	return &accessSystemView{
		reader:      reader,
		storages:    map[string]*dwsv1alpha7.Storage{},
		storageErrs: map[string]error{},
	}
}

func (v *accessSystemView) loadSystemConfiguration(ctx context.Context) error {
	if v.systemConfigurationLoaded {
		return v.systemConfigurationErr
	}
	v.systemConfigurationLoaded = true

	systemConfiguration := &dwsv1alpha7.SystemConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: corev1.NamespaceDefault,
		},
	}

	if err := v.reader.Get(ctx, client.ObjectKeyFromObject(systemConfiguration), systemConfiguration); err != nil {
		v.systemConfigurationErr = dwsv1alpha7.NewResourceError("could not get SystemConfiguration %v", client.ObjectKeyFromObject(systemConfiguration)).WithError(err).WithMajor()
		return v.systemConfigurationErr
	}

	v.rabbits = map[string]string{}
	for _, storageNode := range systemConfiguration.Spec.StorageNodes {
		for _, computeAccess := range storageNode.ComputesAccess {
			// The first Rabbit to list a compute wins.
			if _, exists := v.rabbits[computeAccess.Name]; !exists {
				v.rabbits[computeAccess.Name] = storageNode.Name
			}
		}
	}

	v.externalComputes = map[string]struct{}{}
	for _, externalCompute := range systemConfiguration.Spec.ExternalComputeNodes {
		v.externalComputes[externalCompute.Name] = struct{}{}
	}

	return nil
}

// found is false when no Rabbit lists the compute. err means SystemConfiguration could not be read.
func (v *accessSystemView) rabbitForCompute(ctx context.Context, compute string) (rabbit string, found bool, err error) {
	if err := v.loadSystemConfiguration(ctx); err != nil {
		return "", false, err
	}

	rabbit, found = v.rabbits[compute]
	return rabbit, found, nil
}

// err means SystemConfiguration could not be read.
func (v *accessSystemView) isExternalCompute(ctx context.Context, compute string) (bool, error) {
	if err := v.loadSystemConfiguration(ctx); err != nil {
		return false, err
	}

	_, external := v.externalComputes[compute]
	return external, nil
}

// Callers must not modify the returned Storage.
func (v *accessSystemView) storageForRabbit(ctx context.Context, rabbit string) (*dwsv1alpha7.Storage, error) {
	if storage, found := v.storages[rabbit]; found {
		return storage, nil
	}

	if err, found := v.storageErrs[rabbit]; found {
		return nil, err
	}

	storage := &dwsv1alpha7.Storage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rabbit,
			Namespace: corev1.NamespaceDefault,
		},
	}

	if err := v.reader.Get(ctx, client.ObjectKeyFromObject(storage), storage); err != nil {
		v.storageErrs[rabbit] = err
		return nil, err
	}

	v.storages[rabbit] = storage
	return storage, nil
}

// A SystemStatus that cannot be read means not disabled.
func (v *accessSystemView) computeDisabled(ctx context.Context, compute string) bool {
	if !v.systemStatusLoaded {
		v.systemStatusLoaded = true

		systemStatus := &dwsv1alpha7.SystemStatus{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default",
				Namespace: corev1.NamespaceDefault,
			},
		}

		if err := v.reader.Get(ctx, client.ObjectKeyFromObject(systemStatus), systemStatus); err == nil {
			v.systemStatus = systemStatus
		}
	}

	if v.systemStatus == nil {
		return false
	}

	return v.systemStatus.Data.Nodes[compute] == dwsv1alpha7.SystemNodeStatusDisabled
}

func errComputeNotListed(compute string) *dwsv1alpha7.ResourceErrorInfo {
	return dwsv1alpha7.NewResourceError("could not find compute in SystemConfiguration: %s", compute).WithMajor()
}
