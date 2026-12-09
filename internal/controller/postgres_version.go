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
	stderrors "errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	hyperv1 "hyperspike.io/forge-operator/api/v1"
)

// reasonPostgresOperatorTooOld is DatabaseReady's and Ready's reason when the
// installed Zalando Postgres Operator can't run postgresMajorVersion.
const reasonPostgresOperatorTooOld = "PostgresOperatorTooOld"

// errPostgresOperatorTooOld is upsertPG's error when the API server rejects a
// new postgresql's version.
var errPostgresOperatorTooOld = stderrors.New("the Zalando Postgres Operator's CRD rejects Postgres " + postgresMajorVersion)

// zalandoVersionRejected reports whether err is the API server rejecting a
// postgresql because its CRD doesn't list spec.postgresql.version among the
// versions it accepts, as the Zalando operator before v2.0 does for 18.
func zalandoVersionRejected(err error) bool {
	if !errors.IsInvalid(err) {
		return false
	}
	var status errors.APIStatus
	if !stderrors.As(err, &status) {
		return false
	}
	if d := status.Status().Details; d != nil {
		for _, c := range d.Causes {
			if strings.Contains(c.Field, "postgresql.version") {
				return true
			}
		}
	}
	return strings.Contains(status.Status().Message, "postgresql.version")
}

// markPostgresOperatorTooOld reports in DatabaseReady and Ready that the
// Zalando operator must be upgraded before the Forge's database can be
// created, with a warning when that's new.
func (r *ForgeReconciler) markPostgresOperatorTooOld(gitea *hyperv1.Forge) {
	msg := fmt.Sprintf("the installed Zalando Postgres Operator doesn't accept Postgres %s; upgrade it to v2.0 or later",
		postgresMajorVersion)
	if prev := meta.FindStatusCondition(gitea.Status.Conditions, conditionDatabaseReady); prev == nil ||
		prev.Reason != reasonPostgresOperatorTooOld {
		r.Recorder.Eventf(gitea, nil, corev1.EventTypeWarning, reasonPostgresOperatorTooOld, "Database", "%s", msg)
	}
	markGitea(gitea, conditionDatabaseReady, metav1.ConditionFalse, reasonPostgresOperatorTooOld, msg)
	markReady(gitea, false, reasonPostgresOperatorTooOld, msg)
}
