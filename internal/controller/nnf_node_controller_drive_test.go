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
	"testing"

	nnfv1alpha11 "github.com/NearNodeFlash/nnf-sos/api/v1alpha11"
)

func TestDriveStatusChanged(t *testing.T) {
	tests := []struct {
		name string
		old  nnfv1alpha11.NnfResourceStatusType
		new  nnfv1alpha11.NnfResourceStatusType
		want bool
	}{
		{"ready to offline", nnfv1alpha11.ResourceReady, nnfv1alpha11.ResourceOffline, true},
		{"offline to ready", nnfv1alpha11.ResourceOffline, nnfv1alpha11.ResourceReady, true},
		{"ready to not present", nnfv1alpha11.ResourceReady, nnfv1alpha11.ResourceNotPresent, true},
		{"unchanged", nnfv1alpha11.ResourceOffline, nnfv1alpha11.ResourceOffline, false},
		{"first status", "", nnfv1alpha11.ResourceReady, false},
		{"first status offline", "", nnfv1alpha11.ResourceOffline, false},
		{"out of starting", nnfv1alpha11.ResourceStarting, nnfv1alpha11.ResourceReady, false},
	}

	for _, tt := range tests {
		if got := driveStatusChanged(tt.old, tt.new); got != tt.want {
			t.Errorf("%s: driveStatusChanged(%q, %q) = %v, want %v", tt.name, tt.old, tt.new, got, tt.want)
		}
	}
}
