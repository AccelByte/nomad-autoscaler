// Copyright AccelByte Inc. 2026
// SPDX-License-Identifier: MPL-2.0

// Package plugin wraps github.com/huxunpei/nomad-autoscaler-tencent as a
// builtin target plugin for the AccelByte nomad-autoscaler fork.
// It is registered alongside aws-asg, azure-vmss, gce-mig, and
// oci-instance-pool so all providers ship in a single binary.
//
// The wrapper adds tencent_asg_name to the policy target, which is resolved
// to the tencent_group_id the upstream plugin requires.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/nomad-autoscaler/plugins"
	"github.com/hashicorp/nomad-autoscaler/plugins/base"
	"github.com/hashicorp/nomad-autoscaler/plugins/target"
	"github.com/hashicorp/nomad-autoscaler/sdk"
	tencent "github.com/huxunpei/nomad-autoscaler-tencent/plugin"
	as "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/as/v20180419"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

const (
	configKeyRegion     = "tencent_region"
	configKeyAuthMethod = "tencent_auth_method"
	configKeyStateDir   = "tencent_state_dir"
	configKeyGroupID    = "tencent_group_id"
	configKeyGroupName  = "tencent_asg_name"

	lookupTimeout = 10 * time.Second
)

// PluginConfig is used by the autoscaler agent to embed this plugin at compile
// time (internal plugin mode). External deployments can still override it by
// placing a tencent-as binary in plugin_dir.
var PluginConfig = &plugins.InternalPluginConfig{
	Factory: func(l hclog.Logger) interface{} {
		factory := func() target.Target {
			return tencent.Factory(l).(target.Target)
		}
		return newTarget(l, factory, describeGroupIDsByName)
	},
}

// groupLookup returns the IDs of every auto scaling group whose name is
// exactly name.
type groupLookup func(ctx context.Context, region, name string) ([]string, error)

type Target struct {
	innerFactory func() target.Target
	inner        target.Target
	logger       hclog.Logger
	lookup       groupLookup

	mu         sync.Mutex
	region     string
	authMethod string
	lastConfig map[string]string
	groupIDs   map[string]string
	tempDir    string // auto-created state dir; cleaned up on Close
}

var _ target.Target = (*Target)(nil)

func newTarget(logger hclog.Logger, factory func() target.Target, lookup groupLookup) *Target {
	return &Target{
		innerFactory: factory,
		inner:        factory(),
		logger:       logger,
		lookup:       lookup,
		groupIDs:     map[string]string{},
	}
}

func (t *Target) PluginInfo() (*base.PluginInfo, error) { return t.inner.PluginInfo() }

func (t *Target) SetConfig(config map[string]string) error {
	cfg := make(map[string]string, len(config)+1)
	for k, v := range config {
		cfg[k] = v
	}
	if cfg[configKeyStateDir] == "" {
		base := os.Getenv("NOMAD_TASK_DIR")
		if base == "" {
			base = os.TempDir()
		}
		dir := filepath.Join(base, "tencent-as")
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("failed to create state dir %s: %w", dir, err)
		}
		cfg[configKeyStateDir] = dir
		t.mu.Lock()
		t.tempDir = dir
		t.mu.Unlock()
	}
	if err := t.inner.SetConfig(cfg); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.region = cfg[configKeyRegion]
	t.authMethod = cfg[configKeyAuthMethod]
	t.lastConfig = cfg
	return nil
}

func (t *Target) Status(config map[string]string) (*sdk.TargetStatus, error) {
	resolved, err := t.resolveGroup(config)
	if err != nil {
		return nil, err
	}
	status, err := t.inner.Status(resolved)
	if err != nil && isLaunchConfigChanged(err) {
		if resetErr := t.resetInner(config[configKeyGroupName]); resetErr != nil {
			return nil, fmt.Errorf("failed to reset after launch configuration change: %w", resetErr)
		}
		resolved, err = t.resolveGroup(config)
		if err != nil {
			return nil, err
		}
		return t.inner.Status(resolved)
	}
	return status, err
}

func (t *Target) Scale(action sdk.ScalingAction, config map[string]string) error {
	resolved, err := t.resolveGroup(config)
	if err != nil {
		return err
	}
	return t.inner.Scale(action, resolved)
}

func isLaunchConfigChanged(err error) bool {
	return strings.Contains(err.Error(), "LaunchConfigurationChanged")
}

func (t *Target) resetInner(asgName string) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.logger != nil {
		t.logger.Info("launch configuration changed, resetting plugin to accept new configuration",
			"asg_name", asgName)
	}

	if c, ok := t.inner.(interface{ Close() }); ok {
		c.Close()
	}

	// Replace the state directory so the new engine starts with no persisted
	// LaunchConfiguration baseline.
	if t.tempDir != "" {
		os.RemoveAll(t.tempDir)
		if err := os.MkdirAll(t.tempDir, 0700); err != nil {
			return fmt.Errorf("failed to recreate state dir %s: %w", t.tempDir, err)
		}
	}

	t.inner = t.innerFactory()
	t.groupIDs = map[string]string{}

	if t.lastConfig != nil {
		return t.inner.SetConfig(t.lastConfig)
	}
	return nil
}

// Close releases the upstream plugin's resources and removes any auto-created
// state directory.
func (t *Target) Close() {
	if c, ok := t.inner.(interface{ Close() }); ok {
		c.Close()
	}
	t.mu.Lock()
	if t.tempDir != "" {
		os.RemoveAll(t.tempDir)
		t.tempDir = ""
	}
	t.mu.Unlock()
}

// resolveGroup returns a copy of config with tencent_asg_name replaced by the
// resolved tencent_group_id, because the upstream plugin rejects unknown keys.
func (t *Target) resolveGroup(config map[string]string) (map[string]string, error) {
	if _, ok := config[configKeyGroupID]; ok {
		return nil, fmt.Errorf("%s is not supported, use %s", configKeyGroupID, configKeyGroupName)
	}
	name := config[configKeyGroupName]
	if name == "" {
		return nil, fmt.Errorf("%s is required", configKeyGroupName)
	}

	id, err := t.groupID(name)
	if err != nil {
		return nil, err
	}

	resolved := make(map[string]string, len(config))
	for k, v := range config {
		if k != configKeyGroupName {
			resolved[k] = v
		}
	}
	resolved[configKeyGroupID] = id
	return resolved, nil
}

// groupID resolves name once and caches it: a group that is recreated under
// the same name needs an agent restart, as the upstream route state is keyed
// by group ID anyway.
func (t *Target) groupID(name string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if id, ok := t.groupIDs[name]; ok {
		return id, nil
	}
	if t.authMethod != "api_key" {
		return "", fmt.Errorf("%s requires %s = \"api_key\"", configKeyGroupName, configKeyAuthMethod)
	}

	ctx, cancel := context.WithTimeout(context.Background(), lookupTimeout)
	defer cancel()
	ids, err := t.lookup(ctx, t.region, name)
	if err != nil {
		return "", fmt.Errorf("failed to look up auto scaling group %q: %w", name, err)
	}
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("auto scaling group %q not found in %s", name, t.region)
	case 1:
	default:
		return "", fmt.Errorf("auto scaling group name %q matches %d groups in %s: %v", name, len(ids), t.region, ids)
	}

	t.groupIDs[name] = ids[0]
	if t.logger != nil {
		t.logger.Info("resolved auto scaling group", "name", name, "group_id", ids[0])
	}
	return ids[0], nil
}

// describeGroupIDsByName reads the same TENCENTCLOUD_* environment credentials
// the upstream plugin uses in api_key mode.
func describeGroupIDsByName(ctx context.Context, region, name string) ([]string, error) {
	secretID, secretKey := os.Getenv("TENCENTCLOUD_SECRET_ID"), os.Getenv("TENCENTCLOUD_SECRET_KEY")
	if secretID == "" || secretKey == "" {
		return nil, errors.New("TENCENTCLOUD_SECRET_ID and TENCENTCLOUD_SECRET_KEY are required")
	}
	cred := common.NewTokenCredential(secretID, secretKey, os.Getenv("TENCENTCLOUD_TOKEN"))

	prof := profile.NewClientProfile()
	prof.HttpProfile.ReqTimeout = int(lookupTimeout / time.Second)
	client, err := as.NewClient(cred, region, prof)
	if err != nil {
		return nil, err
	}

	req := as.NewDescribeAutoScalingGroupsRequest()
	req.Filters = []*as.Filter{{
		Name:   common.StringPtr("auto-scaling-group-name"),
		Values: common.StringPtrs([]string{name}),
	}}
	req.Limit = common.Uint64Ptr(100)

	resp, err := client.DescribeAutoScalingGroupsWithContext(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Response == nil {
		return nil, errors.New("empty DescribeAutoScalingGroups response")
	}

	var ids []string
	for _, g := range resp.Response.AutoScalingGroupSet {
		if g == nil || g.AutoScalingGroupName == nil || g.AutoScalingGroupId == nil {
			continue
		}
		if *g.AutoScalingGroupName == name {
			ids = append(ids, *g.AutoScalingGroupId)
		}
	}
	return ids, nil
}
