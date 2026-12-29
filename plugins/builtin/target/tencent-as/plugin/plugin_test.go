// Copyright AccelByte Inc. 2026
// SPDX-License-Identifier: MPL-2.0

package plugin

import (
	"context"
	"errors"
	"testing"

	"github.com/hashicorp/nomad-autoscaler/plugins/base"
	"github.com/hashicorp/nomad-autoscaler/plugins/target"
	"github.com/hashicorp/nomad-autoscaler/sdk"
	"github.com/shoenig/test/must"
)

type fakeInner struct {
	statusConfig map[string]string
	scaleConfig  map[string]string
	statusErr    error
	closed       bool
}

func (f *fakeInner) PluginInfo() (*base.PluginInfo, error) {
	return &base.PluginInfo{Name: "tencent-as", PluginType: sdk.PluginTypeTarget}, nil
}
func (f *fakeInner) SetConfig(map[string]string) error { return nil }
func (f *fakeInner) Status(config map[string]string) (*sdk.TargetStatus, error) {
	f.statusConfig = config
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return &sdk.TargetStatus{Ready: true, Count: 1}, nil
}
func (f *fakeInner) Scale(_ sdk.ScalingAction, config map[string]string) error {
	f.scaleConfig = config
	return nil
}
func (f *fakeInner) Close() { f.closed = true }

type fakeLookup struct {
	ids   []string
	err   error
	calls int
}

func (f *fakeLookup) lookup(_ context.Context, region, name string) ([]string, error) {
	f.calls++
	return f.ids, f.err
}

func newTestTarget(t *testing.T, lookup *fakeLookup, authMethod string) (*Target, *fakeInner) {
	t.Helper()
	inner := &fakeInner{}
	factory := func() target.Target { return inner }
	tgt := newTarget(nil, factory, lookup.lookup)
	must.NoError(t, tgt.SetConfig(map[string]string{
		configKeyRegion:     "na-siliconvalley",
		configKeyAuthMethod: authMethod,
	}))
	return tgt, inner
}

func TestStatus_ResolvesNameToGroupID(t *testing.T) {
	lookup := &fakeLookup{ids: []string{"asg-fc4dwxuk"}}
	tgt, inner := newTestTarget(t, lookup, "api_key")

	policy := map[string]string{configKeyGroupName: "workload-ttx2-tcc-s", "node_class": "workload-ttx2.tcc.s"}
	_, err := tgt.Status(policy)
	must.NoError(t, err)

	must.Eq(t, map[string]string{configKeyGroupID: "asg-fc4dwxuk", "node_class": "workload-ttx2.tcc.s"}, inner.statusConfig)
	must.MapContainsKey(t, policy, configKeyGroupName)
}

func TestScale_UsesCachedGroupID(t *testing.T) {
	lookup := &fakeLookup{ids: []string{"asg-fc4dwxuk"}}
	tgt, inner := newTestTarget(t, lookup, "api_key")
	policy := map[string]string{configKeyGroupName: "workload-ttx2-tcc-s"}

	_, err := tgt.Status(policy)
	must.NoError(t, err)
	must.NoError(t, tgt.Scale(sdk.ScalingAction{Count: 2}, policy))

	must.Eq(t, "asg-fc4dwxuk", inner.scaleConfig[configKeyGroupID])
	must.Eq(t, 1, lookup.calls)
}

func TestStatus_ResolveErrors(t *testing.T) {
	cases := []struct {
		name       string
		authMethod string
		lookup     *fakeLookup
		policy     map[string]string
		wantErr    string
	}{
		{
			name:       "group id rejected",
			authMethod: "api_key",
			lookup:     &fakeLookup{ids: []string{"asg-a"}},
			policy:     map[string]string{configKeyGroupID: "asg-a"},
			wantErr:    "tencent_group_id is not supported",
		},
		{
			name:       "group id rejected alongside name",
			authMethod: "api_key",
			lookup:     &fakeLookup{ids: []string{"asg-a"}},
			policy:     map[string]string{configKeyGroupName: "a", configKeyGroupID: "asg-a"},
			wantErr:    "tencent_group_id is not supported",
		},
		{
			name:       "missing name",
			authMethod: "api_key",
			lookup:     &fakeLookup{ids: []string{"asg-a"}},
			policy:     map[string]string{"node_class": "workload-ttx2.tcc.s"},
			wantErr:    "tencent_asg_name is required",
		},
		{
			name:       "empty name",
			authMethod: "api_key",
			lookup:     &fakeLookup{ids: []string{"asg-a"}},
			policy:     map[string]string{configKeyGroupName: ""},
			wantErr:    "tencent_asg_name is required",
		},
		{
			name:       "not found",
			authMethod: "api_key",
			lookup:     &fakeLookup{},
			policy:     map[string]string{configKeyGroupName: "missing"},
			wantErr:    "not found",
		},
		{
			name:       "ambiguous name",
			authMethod: "api_key",
			lookup:     &fakeLookup{ids: []string{"asg-a", "asg-b"}},
			policy:     map[string]string{configKeyGroupName: "dup"},
			wantErr:    "matches 2 groups",
		},
		{
			name:       "lookup failure",
			authMethod: "api_key",
			lookup:     &fakeLookup{err: errors.New("AuthFailure")},
			policy:     map[string]string{configKeyGroupName: "a"},
			wantErr:    "AuthFailure",
		},
		{
			name:       "instance identity unsupported",
			authMethod: "instance_identity",
			lookup:     &fakeLookup{ids: []string{"asg-a"}},
			policy:     map[string]string{configKeyGroupName: "a"},
			wantErr:    "requires tencent_auth_method",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tgt, inner := newTestTarget(t, tc.lookup, tc.authMethod)
			_, err := tgt.Status(tc.policy)
			must.ErrorContains(t, err, tc.wantErr)
			must.Nil(t, inner.statusConfig)
		})
	}
}

func TestStatus_ResetsOnLaunchConfigurationChanged(t *testing.T) {
	firstInner := &fakeInner{statusErr: errors.New("LaunchConfigurationChanged")}
	secondInner := &fakeInner{}
	calls := 0
	factory := func() target.Target {
		calls++
		if calls == 1 {
			return firstInner
		}
		return secondInner
	}
	lookup := &fakeLookup{ids: []string{"asg-fc4dwxuk"}}
	tgt := newTarget(nil, factory, lookup.lookup)
	must.NoError(t, tgt.SetConfig(map[string]string{
		configKeyRegion:     "na-siliconvalley",
		configKeyAuthMethod: "api_key",
	}))

	policy := map[string]string{configKeyGroupName: "workload-ttx2-tcc-s"}
	status, err := tgt.Status(policy)
	must.NoError(t, err)
	must.Eq(t, int64(1), status.Count)
	must.True(t, firstInner.closed)
	must.Eq(t, "asg-fc4dwxuk", secondInner.statusConfig[configKeyGroupID])
	must.Eq(t, 2, calls)
}

func TestResolveGroup_FailedLookupIsNotCached(t *testing.T) {
	lookup := &fakeLookup{err: errors.New("RequestLimitExceeded")}
	tgt, _ := newTestTarget(t, lookup, "api_key")
	policy := map[string]string{configKeyGroupName: "workload-ttx2-tcc-s"}

	_, err := tgt.Status(policy)
	must.Error(t, err)

	lookup.err, lookup.ids = nil, []string{"asg-fc4dwxuk"}
	_, err = tgt.Status(policy)
	must.NoError(t, err)
	must.Eq(t, 2, lookup.calls)
}
