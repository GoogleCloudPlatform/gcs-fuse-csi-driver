/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package testsuites

import (
	"testing"
	"time"
)

func TestIsValidAnywhereCacheState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state string
		want  bool
	}{
		{acCreating, true},
		{"CREATING", true},
		{acReady, true},
		{"RUNNING", true},
		{acDisabled, false},
		{"DISABLED", false},
		{acPaused, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isValidAnywhereCacheState(tc.state); got != tc.want {
			t.Errorf("isValidAnywhereCacheState(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestClassifyCacheForTeardown(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state string
		want  acCleanupAction
	}{
		{acCreating, acCleanupSkip},
		{"CREATING", acCleanupSkip},
		{acDisabled, acCleanupWaitOnly},
		{"DISABLED", acCleanupWaitOnly},
		{acReady, acCleanupDisableAndWait},
		{"RUNNING", acCleanupDisableAndWait},
		{acPaused, acCleanupDisableAndWait},
		{"PAUSED", acCleanupDisableAndWait},
	}
	for _, tc := range cases {
		if got := classifyCacheForTeardown(tc.state); got != tc.want {
			t.Errorf("classifyCacheForTeardown(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestShouldDisableStaleCache(t *testing.T) {
	t.Parallel()
	cases := []struct {
		state string
		want  bool
	}{
		{acReady, true},
		{"RUNNING", true},
		{acPaused, true},
		{"PAUSED", true},
		{acCreating, false},
		{"CREATING", false},
		{acDisabled, false},
		{"DISABLED", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := shouldDisableStaleCache(tc.state); got != tc.want {
			t.Errorf("shouldDisableStaleCache(%q) = %v, want %v", tc.state, got, tc.want)
		}
	}
}

func TestIsStaleACBucket(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		created time.Time
		want    bool
	}{
		{"zero time", time.Time{}, false},
		{"recent bucket", now.Add(-30 * time.Minute), false},
		{"just under cutoff", now.Add(-staleACBucketAge + time.Second), false},
		{"at cutoff", now.Add(-staleACBucketAge), true},
		{"old bucket", now.Add(-48 * time.Hour), true},
	}
	for _, tc := range cases {
		if got := isStaleACBucket(tc.created, now); got != tc.want {
			t.Errorf("%s: isStaleACBucket() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
