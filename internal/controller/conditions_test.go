/*
Copyright 2026 Dan Molik.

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
	"encoding/json"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// statusClient returns a client whose status patches fail with patchErr,
// and counts them in *patches. The last patch's body goes in *body.
func statusClient(t *testing.T, patchErr error, patches *int, body *[]byte) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := hyperv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).Build(), interceptor.Funcs{
		SubResourcePatch: func(_ context.Context, _ client.Client, _ string, obj client.Object,
			patch client.Patch, _ ...client.SubResourcePatchOption) error {
			*patches++
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			*body = data
			return patchErr
		},
	})
}

// statusObjects returns a User as a reconcile read it, at resourceVersion
// 1, and as the reconcile left it: updated to resourceVersion 2 (adding a
// finalizer) and with a new status.
func statusObjects() (obj, before *hyperv1.User) {
	before = &hyperv1.User{ObjectMeta: metav1.ObjectMeta{Name: "status-user", Namespace: DEFAULT, ResourceVersion: "1"}}
	obj = before.DeepCopy()
	obj.ResourceVersion = "2"
	markReadyCondition(obj, &obj.Status.Conditions, nil, metav1.ConditionTrue, reasonSynced, "")
	return obj, before
}

func TestPatchStatus(t *testing.T) {
	var patches int
	var body []byte
	c := statusClient(t, nil, &patches, &body)

	obj, before := statusObjects()
	if err := patchStatus(context.Background(), c, obj, before, false); err != nil || patches != 0 {
		t.Fatalf("unchanged status: err %v, %d patches, want none", err, patches)
	}

	if err := patchStatus(context.Background(), c, obj, before, true); err != nil || patches != 1 {
		t.Fatalf("changed status: err %v, %d patches, want 1", err, patches)
	}
	// The optimistic lock is against the latest resourceVersion the
	// reconcile saw, not the one it read: locking on the stale one would
	// conflict after every finalizer update and cost another reconcile.
	var patch struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &patch); err != nil {
		t.Fatal(err)
	}
	if patch.Metadata.ResourceVersion != "2" {
		t.Errorf("patch locks on resourceVersion %q, want 2: %s", patch.Metadata.ResourceVersion, body)
	}
}

func TestFinishStatus(t *testing.T) {
	gr := schema.GroupResource{Group: hyperv1.SchemeGroupVersion.Group, Resource: "users"}
	reconcileErr := errors.New("gitea is unreachable")
	writeErr := errors.New("etcd is unavailable")
	res := ctrl.Result{RequeueAfter: time.Minute}

	for _, tc := range []struct {
		name      string
		reconcile error
		write     error
		wantRes   ctrl.Result
		wantErr   error
	}{
		{"both succeed", nil, nil, res, nil},
		{"the reconcile fails", reconcileErr, nil, res, reconcileErr},
		{"the object is gone", nil, apierrors.NewNotFound(gr, "status-user"), res, nil},
		{"the read was stale", nil, apierrors.NewConflict(gr, "status-user", errors.New("modified")),
			ctrl.Result{RequeueAfter: time.Second}, nil},
		{"the write fails", nil, writeErr, res, writeErr},
		// The reconcile's error is the one to report; the write's is logged.
		{"both fail", reconcileErr, writeErr, res, reconcileErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patches int
			var body []byte
			c := statusClient(t, tc.write, &patches, &body)
			obj, before := statusObjects()
			gotRes, err := finishStatus(context.Background(), c, obj, before, true, res, tc.reconcile)
			if gotRes != tc.wantRes {
				t.Errorf("result %+v, want %+v", gotRes, tc.wantRes)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("error %v, want %v", err, tc.wantErr)
			}
			if patches != 1 {
				t.Errorf("%d status patches, want 1", patches)
			}
		})
	}
}
