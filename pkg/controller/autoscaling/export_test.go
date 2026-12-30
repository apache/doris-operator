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

package autoscaling

import (
	"net/http"

	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NewSimulated returns the engine that New returns for a manager. The tests of
// package autoscaling_test, which run the whole Operator, use it.
func NewSimulated(c client.Client, x Executor, recorder record.EventRecorder, metrics http.RoundTripper) *Engine {
	return &Engine{Client: c, executor: x, recorder: recorder, metrics: metricReader{"http://metrics", &http.Client{Transport: metrics}}}
}
