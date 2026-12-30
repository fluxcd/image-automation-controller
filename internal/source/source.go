/*
Copyright 2024 The Flux authors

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

package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/Masterminds/sprig/v3"
	"github.com/fluxcd/pkg/cache"
	"github.com/fluxcd/pkg/git"
	"github.com/fluxcd/pkg/git/gogit"
	"github.com/fluxcd/pkg/git/repository"
	"github.com/fluxcd/pkg/runtime/acl"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/spiffe/go-spiffe/v2/exp/brokerapi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/fluxcd/pkg/runtime/logger"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	imagev1 "github.com/fluxcd/image-automation-controller/api/v1"
	"github.com/fluxcd/image-automation-controller/internal/update"
)

// ErrInvalidSourceConfiguration is an error for invalid source configuration.
var ErrInvalidSourceConfiguration = errors.New("invalid source configuration")

// RemovedTemplateFieldError represents an error when a removed template field is used.
type RemovedTemplateFieldError struct {
	Field string
}

func (e *RemovedTemplateFieldError) Error() string {
	switch e.Field {
	case ".Updated":
		return "template uses removed '.Updated' field. Please use '.Changed' instead. See: https://fluxcd.io/flux/components/image/imageupdateautomations/#message-template"
	case ".Changed.ImageResult":
		return "template uses removed '.Changed.ImageResult' field. Please use '.Changed.FileChanges' or '.Changed.Objects' instead. See: https://fluxcd.io/flux/components/image/imageupdateautomations/#message-template"
	default:
		return fmt.Sprintf("template uses removed '%s' field. See: https://fluxcd.io/flux/components/image/imageupdateautomations/#message-template", e.Field)
	}
}

func (e *RemovedTemplateFieldError) Is(target error) bool {
	return errors.Is(target, ErrRemovedTemplateField)
}

// ErrRemovedTemplateField is a sentinel error for removed template field usage.
var ErrRemovedTemplateField = &RemovedTemplateFieldError{}

// PushBranchError is returned by CommitAndPush when pushing the commit to the
// push branch fails. The push may still have reached the remote, for example
// when it timed out after the remote accepted it.
type PushBranchError struct {
	// Revision is the revision of the commit that failed to be pushed.
	Revision string
	// Message is the message of the commit that failed to be pushed.
	Message string
	Err     error
}

func (e *PushBranchError) Error() string {
	return e.Err.Error()
}

func (e *PushBranchError) Unwrap() error {
	return e.Err
}

const defaultMessageTemplate = `Update from image update automation`

// TemplateData is the type of the value given to the commit message
// template.
type TemplateData struct {
	AutomationObject types.NamespacedName
	Changed          update.Result
	Values           map[string]string
}

// SourceManager manages source.
type SourceManager struct {
	srcCfg           *gitSrcCfg
	automationObjKey types.NamespacedName
	gitClient        *gogit.Client
	workingDir       string
	cloneCfg         repository.CloneConfig
}

// SourceOptions contains the optional attributes of SourceManager.
type SourceOptions struct {
	noCrossNamespaceRef    bool
	gitAllBranchReferences bool
	tokenCache             *cache.TokenCache
	spiffeBroker           *brokerapi.Client
	objName                string
	objNamespace           string
	defaultServiceAccount  string
}

// SourceOption configures the SourceManager options.
type SourceOption func(*SourceOptions)

// WithSourceOptionNoCrossNamespaceRef configures the SourceManager to disable
// cross namespace references.
func WithSourceOptionNoCrossNamespaceRef() SourceOption {
	return func(so *SourceOptions) {
		so.noCrossNamespaceRef = true
	}
}

// WithSourceOptionGitAllBranchReferences configures the SourceManager to fetch
// all the Git branch references that are present in the remote repository.
func WithSourceOptionGitAllBranchReferences() SourceOption {
	return func(so *SourceOptions) {
		so.gitAllBranchReferences = true
	}
}

// WithSourceOptionTokenCache configures the SourceManager to use the provided
// token cache.
func WithSourceOptionTokenCache(tc *cache.TokenCache) SourceOption {
	return func(so *SourceOptions) {
		so.tokenCache = tc
	}
}

// WithSourceOptionSPIFFEBroker configures the SourceManager to use the given
// SPIFFE Broker client for the `spiffe` credential provider.
func WithSourceOptionSPIFFEBroker(client *brokerapi.Client) SourceOption {
	return func(so *SourceOptions) {
		so.spiffeBroker = client
	}
}

// WithSourceOptionInvolvedObject configures the SourceManager to use the
// provided ImageUpdateAutomation object.
func WithSourceOptionInvolvedObject(name, namespace string) SourceOption {
	return func(so *SourceOptions) {
		so.objName = name
		so.objNamespace = namespace
	}
}

// WithSourceOptionDefaultServiceAccount configures the default ServiceAccount
// used for provider authentication when the GitRepository does not specify one.
func WithSourceOptionDefaultServiceAccount(name string) SourceOption {
	return func(so *SourceOptions) {
		so.defaultServiceAccount = name
	}
}

// NewSourceManager takes all the provided inputs, validates them and returns a
// SourceManager which can be used to operate on the configured source.
func NewSourceManager(ctx context.Context, c client.Client, obj *imagev1.ImageUpdateAutomation, options ...SourceOption) (*SourceManager, error) {
	opts := &SourceOptions{}
	for _, o := range options {
		o(opts)
	}

	// Only GitRepository source is supported.
	if obj.Spec.SourceRef.Kind != sourcev1.GitRepositoryKind {
		return nil, fmt.Errorf("source kind '%s' not supported: %w", obj.Spec.SourceRef.Kind, ErrInvalidSourceConfiguration)
	}

	if obj.Spec.GitSpec == nil {
		return nil, fmt.Errorf("source kind '%s' necessitates field .spec.git: %w", sourcev1.GitRepositoryKind, ErrInvalidSourceConfiguration)
	}

	// Build source reference configuration to fetch and validate it.
	srcNamespace := obj.GetNamespace()
	if obj.Spec.SourceRef.Namespace != "" {
		srcNamespace = obj.Spec.SourceRef.Namespace
	}

	// srcKey is the GitRepository object key.
	srcKey := types.NamespacedName{Name: obj.Spec.SourceRef.Name, Namespace: srcNamespace}
	// originKey is the update automation object key.
	originKey := client.ObjectKeyFromObject(obj)

	// Check if the source is accessible.
	if opts.noCrossNamespaceRef && srcKey.Namespace != obj.GetNamespace() {
		return nil, acl.AccessDeniedError(fmt.Sprintf("can't access '%s/%s', cross-namespace references have been blocked", sourcev1.GitRepositoryKind, srcKey))
	}

	gitSrcCfg, err := buildGitConfig(ctx, c, originKey, srcKey, obj, *opts)
	if err != nil {
		return nil, err
	}

	workDir, err := newWorkingDir(gitSrcCfg.srcKey)
	if err != nil {
		return nil, err
	}

	sm := &SourceManager{
		srcCfg:           gitSrcCfg,
		automationObjKey: originKey,
		workingDir:       workDir,
	}
	return sm, nil
}

// newWorkingDir creates a temporary working directory for the given source.
func newWorkingDir(srcKey types.NamespacedName) (string, error) {
	return os.MkdirTemp("", fmt.Sprintf("%s-%s", srcKey.Namespace, srcKey.Name))
}

// CreateWorkingDirectory creates a working directory for the SourceManager.
func (sm SourceManager) WorkDirectory() string {
	return sm.workingDir
}

// Cleanup deletes the working directory of the SourceManager.
func (sm SourceManager) Cleanup() error {
	return os.RemoveAll(sm.workingDir)
}

// SwitchBranch returns if the checkout branch and push branch are different.
func (sm SourceManager) SwitchBranch() bool {
	return sm.srcCfg.switchBranch
}

// CheckoutOption allows configuring the checkout options.
type CheckoutOption func(*repository.CloneConfig)

// WithCheckoutOptionLastObserved is a CheckoutOption option to configure the
// last observed commit.
func WithCheckoutOptionLastObserved(commit string) CheckoutOption {
	return func(cc *repository.CloneConfig) {
		cc.LastObservedCommit = commit
	}
}

// WithCheckoutOptionShallowClone is a CheckoutOption option to configure
// shallow clone.
func WithCheckoutOptionShallowClone() CheckoutOption {
	return func(cc *repository.CloneConfig) {
		cc.ShallowClone = true
	}
}

// WithCheckoutOptionSparseCheckoutDirectories is a CheckoutOption option to configure
// SparseCheckoutDirectories.
func WithCheckoutOptionSparseCheckoutDirectories(updatePath string) CheckoutOption {
	return func(cc *repository.CloneConfig) {
		cleanedPath := filepath.Clean(updatePath)
		if cleanedPath == "." {
			// Do not set SparseCheckoutDirectories if repository root is specified
			return
		}
		cc.SparseCheckoutDirectories = []string{cleanedPath}
	}
}

// CheckoutSource clones and checks out the source. If a push branch is
// configured that doesn't match with the checkout branch, a checkout to the
// push branch is also performed. This ensures any change and push operation
// following the checkout happens on the push branch.
func (sm *SourceManager) CheckoutSource(ctx context.Context, options ...CheckoutOption) (*git.Commit, error) {
	// Configuration clone options.
	cloneCfg := repository.CloneConfig{}
	if sm.srcCfg.checkoutRef != nil {
		cloneCfg.Tag = sm.srcCfg.checkoutRef.Tag
		cloneCfg.SemVer = sm.srcCfg.checkoutRef.SemVer
		cloneCfg.Commit = sm.srcCfg.checkoutRef.Commit
		cloneCfg.Branch = sm.srcCfg.checkoutRef.Branch
		cloneCfg.RefName = sm.srcCfg.checkoutRef.Name
	}
	// Apply checkout configurations.
	for _, o := range options {
		o(&cloneCfg)
	}
	sm.cloneCfg = cloneCfg
	return sm.clone(ctx, cloneCfg)
}

// clone clones the source into the working directory, and checks out the push
// branch if it differs from the checkout branch.
func (sm *SourceManager) clone(ctx context.Context, cloneCfg repository.CloneConfig) (*git.Commit, error) {
	var err error
	sm.gitClient, err = gogit.NewClient(sm.workingDir, sm.srcCfg.authOpts, sm.srcCfg.clientOpts...)
	if err != nil {
		return nil, err
	}

	gitOpCtx, cancel := context.WithTimeout(ctx, sm.srcCfg.timeout.Duration)
	defer cancel()
	commit, err := sm.gitClient.Clone(gitOpCtx, sm.srcCfg.url, cloneCfg)
	if err != nil {
		return nil, err
	}
	if sm.srcCfg.switchBranch {
		if err := sm.gitClient.SwitchBranch(gitOpCtx, sm.srcCfg.pushBranch); err != nil {
			return nil, err
		}
	}
	return commit, nil
}

// PushConfig configures the options used in push operation.
type PushConfig func(*repository.PushConfig)

// WithPushConfigForce configures the PushConfig to use force.
func WithPushConfigForce() PushConfig {
	return func(pc *repository.PushConfig) {
		pc.Force = true
	}
}

// buildPushConfig returns the push configuration set by the given options.
func buildPushConfig(pushOptions []PushConfig) repository.PushConfig {
	pushConfig := repository.PushConfig{}
	for _, po := range pushOptions {
		po(&pushConfig)
	}
	return pushConfig
}

// buildRefspecPushConfig returns a push configuration for an explicit refspec.
func buildRefspecPushConfig(pushConfig repository.PushConfig, refspec string) repository.PushConfig {
	pushConfig.Refspecs = []string{refspec}
	return pushConfig
}

// WithPushConfigOptions configures the PushConfig Options that are used in
// push.
func WithPushConfigOptions(opts map[string]string) PushConfig {
	return func(pc *repository.PushConfig) {
		pc.Options = opts
	}
}

// CommitAndPush performs a commit in the source and pushes it to the remote
// repository.
func (sm SourceManager) CommitAndPush(ctx context.Context, obj *imagev1.ImageUpdateAutomation, policyResult update.Result, pushOptions ...PushConfig) (*PushResult, error) {
	tracelog := log.FromContext(ctx).V(logger.TraceLevel)

	// Make sure there were file changes that need to be committed.
	if len(policyResult.FileChanges) == 0 {
		return nil, nil
	}

	// Perform a Git commit.
	templateValues := &TemplateData{
		AutomationObject: sm.automationObjKey,
		Changed:          policyResult,
		Values:           obj.Spec.GitSpec.Commit.MessageTemplateValues,
	}
	commitMsg, err := templateMsg(obj.Spec.GitSpec.Commit.MessageTemplate, templateValues)
	if err != nil {
		return nil, err
	}
	signature := git.Signature{
		Name:  obj.Spec.GitSpec.Commit.Author.Name,
		Email: obj.Spec.GitSpec.Commit.Author.Email,
		When:  time.Now(),
	}

	commitOpts := []repository.CommitOption{}
	if sm.srcCfg.commitSigner != nil {
		commitOpts = append(commitOpts, repository.WithSigner(sm.srcCfg.commitSigner))
	}

	var rev string
	var commitErr error
	rev, commitErr = sm.gitClient.Commit(
		git.Commit{
			Author:  signature,
			Message: commitMsg,
		},
		commitOpts...,
	)

	if commitErr != nil {
		if !errors.Is(commitErr, git.ErrNoStagedFiles) {
			return nil, commitErr
		}
		log.FromContext(ctx).Info("no changes made in the source; no commit")
		return nil, nil
	}

	// Push the commit to push branch.
	gitOpCtx, cancel := context.WithTimeout(ctx, sm.srcCfg.timeout.Duration)
	defer cancel()
	pushConfig := buildPushConfig(pushOptions)
	if err := sm.gitClient.Push(gitOpCtx, pushConfig); err != nil {
		return nil, &PushBranchError{Revision: rev, Message: commitMsg, Err: err}
	}
	tracelog.Info("pushed commit to push branch", "revision", rev, "branch", sm.srcCfg.pushBranch)

	return sm.pushToRefspec(gitOpCtx, rev, commitMsg, pushConfig)
}

// CompletePush completes a push that failed with pushErr, but reached the
// remote nonetheless, for example because it timed out after the remote
// accepted it. Call it after RefreshToRemote. If the push branch is at the
// commit of the failed push, it pushes the commit to the push refspec, if
// any, and returns the result and true. Otherwise, it returns false, and the
// changes have to be applied and pushed again.
func (sm SourceManager) CompletePush(ctx context.Context, pushErr *PushBranchError, pushOptions ...PushConfig) (*PushResult, bool, error) {
	// A push branch created from the checkout branch tells nothing about the
	// state of the push branch on the remote.
	if sm.srcCfg.switchBranch && sm.srcCfg.ignoreRemotePushBranch {
		return nil, false, nil
	}
	head, err := sm.gitClient.Head()
	if err != nil {
		return nil, false, fmt.Errorf("failed to resolve HEAD: %w", err)
	}
	if head != pushErr.Revision {
		return nil, false, nil
	}

	gitOpCtx, cancel := context.WithTimeout(ctx, sm.srcCfg.timeout.Duration)
	defer cancel()
	pushResult, err := sm.pushToRefspec(gitOpCtx, pushErr.Revision, pushErr.Message, buildPushConfig(pushOptions))
	return pushResult, true, err
}

// pushToRefspec pushes the commit rev, which is on the push branch, to the
// push refspec, if any, and returns the result of pushing the commit.
func (sm SourceManager) pushToRefspec(ctx context.Context, rev, commitMsg string, pushConfig repository.PushConfig) (*PushResult, error) {
	var pushedRefspecs []string
	if sm.srcCfg.pushRefspec != "" {
		refspecPushConfig := buildRefspecPushConfig(pushConfig, sm.srcCfg.pushRefspec)
		if err := sm.gitClient.Push(ctx, refspecPushConfig); err != nil {
			return nil, err
		}
		pushedRefspecs = refspecPushConfig.Refspecs
		log.FromContext(ctx).V(logger.TraceLevel).Info("pushed commit to refspec", "revision", rev, "refspecs", pushedRefspecs)
	}

	// Construct the result of the push operation and return.
	prOpts := []PushResultOption{WithPushResultRefspec(pushedRefspecs)}
	if sm.srcCfg.switchBranch {
		prOpts = append(prOpts, WithPushResultSwitchBranch())
	}
	return NewPushResult(sm.srcCfg.pushBranch, rev, commitMsg, prOpts...)
}

// RefreshToRemote catches up with the remote after a failed push by cloning
// the source again into a new working directory, discarding local commits
// and changes, so that they can be recomputed and pushed again. A separate
// push branch that is based on its remote state is cloned on its own, as
// only its tip is needed, unless a push refspec is set, as it can refer to
// the checkout branch. If cloning the push branch fails, for example because
// it does not exist on the remote, the source is cloned as at the last
// checkout.
//
// Fetching into the existing clone is avoided, as it does not work with every
// Git server with go-git, and a shallow clone of a single branch costs about
// as much.
func (sm *SourceManager) RefreshToRemote(ctx context.Context) error {
	if sm.srcCfg.switchBranch && !sm.srcCfg.ignoreRemotePushBranch && sm.srcCfg.pushRefspec == "" {
		err := sm.cloneAgain(ctx, true)
		if err == nil || ctx.Err() != nil {
			return err
		}
		// The error is left out, as it can contain the repository URL.
		log.FromContext(ctx).Info("failed to clone the push branch, cloning the checkout reference",
			"branch", sm.srcCfg.pushBranch)
	}
	return sm.cloneAgain(ctx, false)
}

// cloneAgain replaces the working directory with a new clone of the source,
// using the configuration of the last checkout. With pushBranchOnly, only the
// push branch is cloned and checked out.
func (sm *SourceManager) cloneAgain(ctx context.Context, pushBranchOnly bool) error {
	if err := os.RemoveAll(sm.workingDir); err != nil {
		return fmt.Errorf("failed to remove working directory: %w", err)
	}
	workDir, err := newWorkingDir(sm.srcCfg.srcKey)
	if err != nil {
		return err
	}
	sm.workingDir = workDir

	// With the last observed commit set, nothing is cloned if the remote has
	// not changed since.
	cloneCfg := sm.cloneCfg
	cloneCfg.LastObservedCommit = ""
	if !pushBranchOnly {
		_, err = sm.clone(ctx, cloneCfg)
		return err
	}

	cloneCfg.CheckoutStrategy = repository.CheckoutStrategy{Branch: sm.srcCfg.pushBranch}
	clientOpts := append(slices.Clone(sm.srcCfg.clientOpts), gogit.WithSingleBranch(true))
	sm.gitClient, err = gogit.NewClient(sm.workingDir, sm.srcCfg.authOpts, clientOpts...)
	if err != nil {
		return err
	}
	gitOpCtx, cancel := context.WithTimeout(ctx, sm.srcCfg.timeout.Duration)
	defer cancel()
	_, err = sm.gitClient.Clone(gitOpCtx, sm.srcCfg.url, cloneCfg)
	return err
}

// templateMsg renders a msg template, returning the message or an error.
func templateMsg(messageTemplate string, templateValues *TemplateData) (string, error) {
	if messageTemplate == "" {
		messageTemplate = defaultMessageTemplate
	}

	// Includes only functions that are guaranteed to always evaluate to the same result for given input.
	// This removes the possibility of accidentally relying on where or when the template runs.
	// https://github.com/Masterminds/sprig/blob/3ac42c7bc5e4be6aa534e036fb19dde4a996da2e/functions.go#L70
	t, err := template.New("commit message").Funcs(sprig.HermeticTxtFuncMap()).Parse(messageTemplate)
	if err != nil {
		return "", fmt.Errorf("unable to create commit message template from spec: %w", err)
	}

	b := &strings.Builder{}
	if err := t.Execute(b, *templateValues); err != nil {
		if removedFieldErr := checkRemovedTemplateField(err); removedFieldErr != nil {
			return "", removedFieldErr
		}
		return "", fmt.Errorf("failed to run template from spec: %w", err)
	}
	return b.String(), nil
}

// checkRemovedTemplateField checks if the template error is due to removed fields
func checkRemovedTemplateField(err error) error {
	removedFieldChecks := []struct {
		fieldName    string
		errorPattern string
	}{
		{".Updated", "can't evaluate field Updated in type source.TemplateData"},
		{".Changed.ImageResult", "can't evaluate field ImageResult in type update.Result"},
	}

	for _, check := range removedFieldChecks {
		if strings.Contains(err.Error(), check.errorPattern) {
			return &RemovedTemplateFieldError{Field: check.fieldName}
		}
	}
	return nil
}

// PushResultOption allows configuring the options of PushResult.
type PushResultOption func(*PushResult)

// WithPushResultSwitchBranch marks the PushResult with switchBranch.
func WithPushResultSwitchBranch() func(*PushResult) {
	return func(pr *PushResult) {
		pr.switchBranch = true
	}
}

// WithPushResultRefspec sets the refspecs in the PushResult.
func WithPushResultRefspec(refspecs []string) func(*PushResult) {
	return func(pr *PushResult) {
		pr.refspecs = append(pr.refspecs, refspecs...)
	}
}

// PushResult is the result of a push operation.
type PushResult struct {
	commit       *git.Commit
	switchBranch bool
	branch       string
	refspecs     []string
	creationTime *metav1.Time
}

// NewPushResult returns a new PushResult.
func NewPushResult(branch string, rev string, commitMsg string, opts ...PushResultOption) (*PushResult, error) {
	if rev == "" {
		return nil, errors.New("empty push commit revision")
	}

	pr := &PushResult{}
	for _, o := range opts {
		o(pr)
	}
	pr.commit = &git.Commit{
		Hash:      git.ExtractHashFromRevision(rev),
		Reference: plumbing.NewBranchReferenceName(branch).String(),
		Message:   commitMsg,
	}
	pr.branch = branch
	pr.creationTime = &metav1.Time{Time: time.Now()}

	return pr, nil
}

// Commit returns the revision of the pushed commit.
func (pr PushResult) Commit() *git.Commit {
	return pr.commit
}

// Time returns the time at which the push was performed.
func (pr PushResult) Time() *metav1.Time {
	return pr.creationTime
}

// SwitchBranch returns if the source has different checkout and push branch.
func (pr PushResult) SwitchBranch() bool {
	return pr.switchBranch
}

// Summary returns a summary of the PushResult.
func (pr PushResult) Summary() string {
	var summary strings.Builder
	shortCommitHash := pr.Commit().Hash.String()
	if len(shortCommitHash) > 7 {
		shortCommitHash = shortCommitHash[:7]
	}
	summary.WriteString(fmt.Sprintf("pushed commit '%s' to branch '%s'", shortCommitHash, pr.branch))
	if len(pr.refspecs) > 0 {
		summary.WriteString(fmt.Sprintf(" and refspecs '%s'", strings.Join(pr.refspecs, "', '")))
	}
	if pr.Commit().Message != "" {
		summary.WriteString(fmt.Sprintf("\n%s", pr.Commit().Message))
	}
	return summary.String()
}

// Notification renders a successful push event. A formatting failure must
// never cause a completed push to be retried.
func (pr PushResult) Notification(format string) string {
	if format == "" {
		return pr.Summary()
	}
	t, err := template.New("notification").Funcs(sprig.HermeticTxtFuncMap()).Parse(format)
	if err != nil {
		return pr.Summary()
	}

	data := struct {
		CommitSHA string
		Branch    string
		Message   string
	}{
		CommitSHA: pr.commit.Hash.String(),
		Branch:    pr.branch,
		Message:   pr.commit.Message,
	}
	var buf strings.Builder
	if err := t.Execute(&buf, data); err != nil || strings.TrimSpace(buf.String()) == "" {
		return pr.Summary()
	}
	return buf.String()
}
