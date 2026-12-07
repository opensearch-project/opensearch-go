// SPDX-License-Identifier: Apache-2.0
//
// The OpenSearch Contributors require contributions made to
// this file be licensed under the Apache-2.0 license or a
// compatible open source license.

//go:build !race && !integration

package opensearchutil

// raceEnabled reports whether the race detector is on, which slows the code it
// instruments by about ten times and so changes what a measurement over real
// work can finish in.
const raceEnabled = false
