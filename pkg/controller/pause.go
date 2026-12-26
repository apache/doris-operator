// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package controller

import (
	dorisv1 "github.com/apache/doris-operator/api/doris/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// reconcilePaused reports whether an administrator paused the cluster.
func reconcilePaused(recorder record.EventRecorder, cluster client.Object) bool {
	for _, key := range []string{dorisv1.AnnotationReconcilePaused, dorisv1.AnnotationReconcilePausedLegacy} {
		switch value := cluster.GetAnnotations()[key]; value {
		case "true":
			recorder.Eventf(cluster, corev1.EventTypeNormal, "ReconcilePaused", "The Operator does not change this cluster while the annotation %s is true. Remove the annotation to continue.", key)
			return true
		case "", "false":
		default:
			recorder.Eventf(cluster, corev1.EventTypeWarning, "InvalidPauseAnnotation", "The annotation %s=%q does not pause this cluster. Only the value \"true\" does.", key, value)
		}
	}
	return false
}
