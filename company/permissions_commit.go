// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	issues_model "gitea.dev/models/issues"
	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/git"
	"gitea.dev/modules/log"
	issue_service "gitea.dev/services/issue"
	files_service "gitea.dev/services/repository/files"

	"go.yaml.in/yaml/v4"
)

// Approving a permission means committing it to `.company/apps.yml` in the
// central deploy repository, with the approving admin as the commit author.
//
// That commit *is* the audit record. "Who allowed this app to reach
// erp.internal, and when" is a question git answers on its own and cannot
// quietly rewrite, whereas a log file written by the Gitea account is only
// as trustworthy as that account. The same reasoning is why the policy has
// one source of truth — what an admin sees on screen and what is actually
// in force cannot drift apart if there is only the file.
//
// Admins never hand-edit the YAML: the approval button writes it.

const appsConfigPath = ".company/apps.yml"

// commitRetries covers the case of two admins approving different requests
// at the same moment. The loser re-reads and re-applies rather than
// clobbering, because both approvals are legitimate and neither should be
// silently lost.
const commitRetries = 3

// ApplyPermissionsOnMerge folds a merged deploy request's approved
// permissions into apps.yml.
//
// What counts as approved is read off the request log in the merge commit,
// not assumed from the merge: an administrator who unticked an item before
// approving decided that item is not granted, and the merge has to mean what
// the file they merged says. See docs/company/permission-lifecycle.md.
//
// Best-effort by design: it runs from the merge notification, and the merge
// has already happened. Failing loudly here would leave an admin looking at
// a merged request with an error, unable to tell what did and did not apply.
// A failure is logged and the permissions simply stay unapplied — the app
// keeps its previous policy, which is the safe direction.
func ApplyPermissionsOnMerge(ctx context.Context, doer *user_model.User, owner, repo string, prID int64, mergedCommitID string) {
	requests := LoadPermissionRequests(owner, repo, prID)
	if len(requests) == 0 {
		return
	}
	requests = decideFromRequestLog(ctx, owner, repo, mergedCommitID, requests)
	// Recorded before anything is written, so the department's own screens and
	// a later reader see what was refused rather than only what landed.
	if err := SavePermissionRequests(owner, repo, prID, requests); err != nil {
		log.Error("company: recording the decisions on deploy request #%d: %v", prID, err)
	}
	sayWhatWasRefused(ctx, doer, prID, refusedItems(requests))

	var lastErr error
	for attempt := range commitRetries {
		err := commitPermissionUpdate(ctx, doer, owner, repo, requests, attempt)
		if err == nil {
			return
		}
		lastErr = err
	}
	log.Error("company: applying approved permissions for %s/%s after %d attempts: %v",
		owner, repo, commitRetries, lastErr)
	// The admin merged and believes the approval took; the build that follows
	// will refuse the very packages they approved. The banner is the one
	// place that can say the two are different.
	SetAppsConfigError(fmt.Errorf("the permissions approved with deploy request #%d for %s/%s could not be written to apps.yml: %w", prID, owner, repo, lastErr))
}

// sayWhatWasRefused posts one comment naming the items the approval did not
// grant.
//
// Without it a department reads "approved", waits for the package they asked
// for, and finds out it was refused when the build fails on it. The refusal
// is a decision somebody made; they should hear it from the request, not from
// a stack trace.
func sayWhatWasRefused(ctx context.Context, doer *user_model.User, prID int64, refused []PermissionRequest) {
	if len(refused) == 0 {
		return
	}
	pr, err := issues_model.GetPullRequestByID(ctx, prID)
	if err != nil || pr.LoadIssue(ctx) != nil || pr.LoadBaseRepo(ctx) != nil {
		log.Error("company: naming the refused items of deploy request #%d: %v", prID, err)
		return
	}
	var b strings.Builder
	b.WriteString("승인되지 않은 항목:\n")
	for _, r := range refused {
		fmt.Fprintf(&b, "\n- %s", r.Detail)
	}
	b.WriteString("\n\n나머지는 승인되어 적용되었습니다. 필요하면 사유를 적어 다시 요청해 주세요.")
	if _, err := issue_service.CreateIssueComment(ctx, doer, pr.BaseRepo, pr.Issue, b.String(), nil); err != nil {
		log.Error("company: naming the refused items of deploy request #%d: %v", prID, err)
	}
}

// decideFromRequestLog marks each item approved or not from the ticks in the
// merged request log.
//
// Falls back to approving everything when the entry has no checkboxes — a
// request written before they existed, whose submitter and approver both read
// it as all-or-nothing — and when the file cannot be read at all, which is
// the behaviour this replaced and the one an administrator pressing approve
// on such a request expects.
func decideFromRequestLog(ctx context.Context, owner, repo, commitID string, requests []PermissionRequest) []PermissionRequest {
	decisions, _ := readRequestLogDecisions(ctx, owner, repo, commitID)
	return decideWithLog(requests, decisions)
}

// decideWithLog is that decision on its own, given the ticks.
//
// No ticks means no checkboxes to read — parseRequestLogDecisions only ever
// reports success with at least one item — which is the fall-back case above.
func decideWithLog(requests []PermissionRequest, decisions map[string]bool) []PermissionRequest {
	ok := len(decisions) > 0
	for i := range requests {
		id := permRequestID(requests[i])
		ticked, inLog := decisions[id]
		switch {
		case !ok || ticked:
			requests[i].Decision = decisionApprove
		case !inLog && requests[i].Decision == decisionApprove:
			// The packages ticked beside "Approve deploy" are recorded by
			// GuardDeployApproval as the merge goes through, so they are never
			// in the file — approved a moment ago by the same person, on the
			// same page, and not something the file is silent about.
		default:
			// Everything else the file does not carry is not approved: a line
			// somebody deleted out of the entry is as unticked as one they
			// unticked.
			requests[i].Decision = decisionReject
		}
	}
	return requests
}

func readRequestLogDecisions(ctx context.Context, owner, repo, commitID string) (map[string]bool, bool) {
	centralOwner, centralName, err := centralDeployOwnerName()
	if err != nil {
		return nil, false
	}
	central, err := repo_model.GetRepositoryByOwnerAndName(ctx, centralOwner, centralName)
	if err != nil {
		return nil, false
	}
	body, found := readCentralFileAt(ctx, central, commitID, requestLogPath(owner, repo))
	if !found {
		return nil, false
	}
	return parseRequestLogDecisions(body)
}

// commitPermissionUpdate reads apps.yml, applies the approved items, and
// commits the result. Re-reads on every attempt so a concurrent approval by
// another admin is merged with rather than overwritten.
func commitPermissionUpdate(ctx context.Context, doer *user_model.User, owner, repo string, requests []PermissionRequest, attempt int) error {
	return commitAppPolicy(ctx, doer, owner, repo, requests, nil, "", attempt)
}

// commitAppPolicy is the one path that writes an app's block in apps.yml.
//
// Approvals and an admin's direct edits go through the same function on
// purpose: both are policy changes, both land as a commit authored by the
// person who made them, and having a second writer would mean two ways for
// the file and what is in force to disagree.
func commitAppPolicy(ctx context.Context, doer *user_model.User, owner, repo string, requests []PermissionRequest, mutate func(*AppSettings), subject string, attempt int) error {
	centralOwner, centralName, err := centralDeployOwnerName()
	if err != nil {
		return err
	}
	central, err := repo_model.GetRepositoryByOwnerAndName(ctx, centralOwner, centralName)
	if err != nil {
		return err
	}

	current, existed, err := readAppsConfigFile(ctx, central)
	if err != nil {
		return err
	}
	key := owner + "/" + repo
	if current.Apps == nil {
		current.Apps = map[string]*AppSettings{}
	}
	// Only this app's own block is touched. Approving pandas for one
	// department must not open it for every other one, which is why the
	// package list written below is `allowExtra` rather than `allow`.
	entry := current.Apps[key]
	if entry == nil {
		entry = &AppSettings{}
	}
	updated := ApplyApprovedPermissions(*entry, requests)
	current.Apps[key] = &updated
	if mutate != nil {
		mutate(&updated)
	}

	body, err := yaml.Marshal(current)
	if err != nil {
		return err
	}

	operation := "update"
	if !existed {
		// The file is created on first approval rather than shipped empty, so
		// an admin never has to set anything up before the platform works.
		operation = "create"
	}
	message := fmt.Sprintf("chore(apps): approve permissions for %s\n\nApproved by %s.", key, doer.Name)
	if subject != "" {
		// Named for what actually changed: there is no request to look up
		// later, so the commit message is the whole record of why.
		message = fmt.Sprintf("chore(apps): %s for %s\n\nChanged directly by %s.", subject, key, doer.Name)
	}
	if attempt > 0 {
		message += fmt.Sprintf("\n\n(retry %d after a concurrent update)", attempt)
	}

	_, err = files_service.ChangeRepoFiles(ctx, central, doer, &files_service.ChangeRepoFilesOptions{
		OldBranch: central.DefaultBranch,
		NewBranch: central.DefaultBranch,
		Message:   message,
		Files: []*files_service.ChangeRepoFile{{
			Operation:     operation,
			TreePath:      appsConfigPath,
			ContentReader: bytes.NewReader(body),
		}},
	})
	if err != nil {
		return err
	}

	// Put the new policy into force immediately. Without this the commit
	// lands but nothing changes until the next restart, and the admin who
	// just approved a package would watch the deploy fail for the same
	// reason all over again.
	if parsed, perr := ParseAppsConfig(body); perr == nil {
		SetAppsConfig(parsed)
	} else {
		SetAppsConfigError(perr)
	}
	return nil
}

// readAppsConfigFile loads the policy file from the central repo's default
// branch. A missing file is not an error — it is the state before the first
// approval.
func readAppsConfigFile(ctx context.Context, central *repo_model.Repository) (*AppsConfig, bool, error) {
	gitRepo, err := git.OpenRepository(ctx, central)
	if err != nil {
		return nil, false, err
	}
	defer gitRepo.Close()

	commit, err := gitRepo.GetBranchCommit(ctx, central.DefaultBranch)
	if err != nil {
		return &AppsConfig{Version: 1}, false, nil //nolint:nilerr // an empty repo has no policy yet
	}
	entry, err := commit.GetTreeEntryByPath(ctx, gitRepo, appsConfigPath)
	if err != nil {
		return &AppsConfig{Version: 1}, false, nil //nolint:nilerr // no file yet is the pre-first-approval state
	}
	blob := entry.Blob(gitRepo)
	body, err := blob.GetBlobBytes(ctx, blob.Size(ctx))
	if err != nil {
		return nil, false, err
	}
	cfg, err := ParseAppsConfig(body)
	if err != nil {
		// Refusing here is deliberate: rewriting a file we could not parse
		// would drop whatever an admin had hand-written in it.
		return nil, true, fmt.Errorf("the current apps.yml could not be parsed, so it was not modified: %w", err)
	}
	return cfg, true, nil
}

// LoadAppsConfigFromRepo refreshes the in-force policy from the central
// repository. Called at startup so a restart picks up whatever is committed.
func LoadAppsConfigFromRepo(ctx context.Context) {
	centralOwner, centralName, err := centralDeployOwnerName()
	if err != nil {
		// No central repo configured yet — the built-in defaults apply, which
		// are the safe ones (no network, no downloads, no packages).
		return
	}
	central, err := repo_model.GetRepositoryByOwnerAndName(ctx, centralOwner, centralName)
	if err != nil {
		// Renamed, transferred or deleted in Gitea's own UI. Falling back to
		// the built-in defaults would quietly reopen every app an admin had
		// closed; the policy last read stays in force, and the admin page
		// says why.
		restoreLastGoodAppsConfig()
		SetAppsConfigError(fmt.Errorf("the central deploy repository %s/%s was not found ([company] CENTRAL_DEPLOY_REPO); the policy last read is still in force", centralOwner, centralName))
		return
	}
	cfg, _, err := readAppsConfigFile(ctx, central)
	if err != nil {
		restoreLastGoodAppsConfig()
		SetAppsConfigError(err)
		return
	}
	SetAppsConfig(cfg)
}

// CommitBasePackages replaces the platform-provided package list.
//
// Written to the same file, by the same route, as an approved permission:
// policy lives in git so that "who changed what every app installs, and
// when" is a question git answers on its own. An admin never edits the YAML —
// the form does it for them.
func CommitBasePackages(ctx context.Context, doer *user_model.User, packages []string) error {
	centralOwner, centralName, err := centralDeployOwnerName()
	if err != nil {
		return err
	}
	central, err := repo_model.GetRepositoryByOwnerAndName(ctx, centralOwner, centralName)
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := range commitRetries {
		current, existed, err := readAppsConfigFile(ctx, central)
		if err != nil {
			return err
		}
		current.Version = 1
		current.Defaults.BasePackages = packages

		body, marshalErr := yaml.Marshal(current)
		if marshalErr != nil {
			return marshalErr
		}
		operation := "update"
		if !existed {
			operation = "create"
		}
		message := fmt.Sprintf("chore(apps): set base packages\n\nChanged by %s: %s.",
			doer.Name, strings.Join(packages, ", "))
		if attempt > 0 {
			message += fmt.Sprintf("\n\n(retry %d after a concurrent update)", attempt)
		}

		_, lastErr = files_service.ChangeRepoFiles(ctx, central, doer, &files_service.ChangeRepoFilesOptions{
			OldBranch: central.DefaultBranch,
			NewBranch: central.DefaultBranch,
			Message:   message,
			Files: []*files_service.ChangeRepoFile{{
				Operation:     operation,
				TreePath:      appsConfigPath,
				ContentReader: bytes.NewReader(body),
			}},
		})
		if lastErr == nil {
			// In force immediately: without this the commit lands and nothing
			// changes until a restart, and the admin who just added a package
			// would watch the next deploy fail without it.
			if parsed, perr := ParseAppsConfig(body); perr == nil {
				SetAppsConfig(parsed)
			} else {
				SetAppsConfigError(perr)
			}
			return nil
		}
	}
	return lastErr
}

// ApproveAppPackages grants packages to one app without a Deploy Request.
//
// The normal route is a department asking and an admin merging, and it stays
// the normal route: the request carries a reason, and the PR puts the code
// and the permission in front of the admin together. But it depends on a
// department being able to raise one, and there are states where they cannot
// — a dependency the platform discovered after their own packages were all
// approved leaves them with nothing to ask for, and an admin watching a
// broken app should not have to talk someone through submitting a form to
// unblock it.
//
// Deliberately the same commit path as an approval, not a side channel: it
// lands in apps.yml, authored by the admin who did it, so the git history
// still answers "who allowed this, and when". The commit message says it was
// granted directly, because that is the part a later reader needs — there is
// no request to look up.
func ApproveAppPackages(ctx context.Context, doer *user_model.User, owner, repo string, packages []string) error {
	requests := make([]PermissionRequest, 0, len(packages))
	for _, name := range packages {
		requests = append(requests, PermissionRequest{
			Kind:     PermKindPackage,
			Value:    name,
			Label:    "company.perm.kind.package",
			Detail:   name,
			Decision: decisionApprove,
			Reason:   "company.perm.approved_directly",
		})
	}
	if len(requests) == 0 {
		return userKeyError("company.err.no_packages_selected")
	}

	var lastErr error
	for attempt := range commitRetries {
		if lastErr = commitPermissionUpdate(ctx, doer, owner, repo, requests, attempt); lastErr == nil {
			// The build failed on exactly these, and they are now allowed, so
			// the record of what is outstanding has to stop saying otherwise.
			clearMissingPackages(owner, repo, packages)
			return nil
		}
	}
	return lastErr
}

// RevokeAppPackage takes one package back off an app's own approved list.
// The next build refuses it, which is the point: what was approved by
// mistake, or is no longer wanted, stops being installable. Same commit
// path as approving, so the record of who removed what is in git too.
func RevokeAppPackage(ctx context.Context, doer *user_model.User, owner, repo, name string) error {
	want := normalizePackageName(name)
	if want == "" {
		return userKeyError("company.err.package_not_approved")
	}
	found := false
	err := setAppPolicy(ctx, doer, owner, repo, "revoke package "+name, func(s *AppSettings) {
		s.Dependencies.AllowExtra, found = withoutPackage(s.Dependencies.AllowExtra, want)
	})
	if err != nil {
		return err
	}
	if !found {
		return userKeyError("company.err.package_not_approved")
	}
	return nil
}

// withoutPackage drops every spelling of one package from a list, and says
// whether there was one to drop.
func withoutPackage(list []string, normalized string) ([]string, bool) {
	kept := slices.DeleteFunc(slices.Clone(list), func(p string) bool { return normalizePackageName(p) == normalized })
	return kept, len(kept) != len(list)
}

// clearMissingPackages drops the names that have just been approved.
func clearMissingPackages(owner, repo string, approved []string) {
	granted := make(map[string]bool, len(approved))
	for _, name := range approved {
		granted[normalizePackageName(name)] = true
	}
	if err := MutateAppState(owner, repo, func(st *AppState) bool {
		kept := slices.DeleteFunc(slices.Clone(st.MissingPackages), func(name string) bool {
			return granted[normalizePackageName(name)]
		})
		if slices.Equal(kept, st.MissingPackages) {
			return false
		}
		st.MissingPackages = kept
		return true
	}); err != nil {
		log.Error("company: %s/%s: clearing approved packages: %v", owner, repo, err)
	}
}

// SetAppNetworkPolicy applies an admin's direct change to what an app may
// reach, inbound or outbound.
//
// The department decides how narrow their app's inbound access is and asks to
// widen it; outbound they can only ask for. This is the other side of that —
// an admin closing something that should not have been open, or opening
// something without waiting for a request to be written. Removal matters more
// than addition: an approval flow that can only ever add is a ratchet, and
// "we approved that by mistake" has to have an answer.
func SetAppNetworkPolicy(ctx context.Context, doer *user_model.User, owner, repo, subject string, mutate func(*AppSettings)) error {
	return setAppPolicy(ctx, doer, owner, repo, subject, mutate)
}

// SetAppLimits applies an admin's change to what one app may consume.
//
// Same machinery and the same audit trail as a network change — it lands as a
// commit on the app's own settings, so "who raised this and when" is answered
// by the history rather than by remembering.
func SetAppLimits(ctx context.Context, doer *user_model.User, owner, repo, subject string, mutate func(*AppSettings)) error {
	return setAppPolicy(ctx, doer, owner, repo, subject, mutate)
}

// setAppPolicy retries because the commit races anyone else writing the same
// file, and losing a policy change to a race is worse than doing it twice.
func setAppPolicy(ctx context.Context, doer *user_model.User, owner, repo, subject string, mutate func(*AppSettings)) error {
	var lastErr error
	for attempt := range commitRetries {
		if lastErr = commitAppPolicy(ctx, doer, owner, repo, nil, mutate, subject, attempt); lastErr == nil {
			return nil
		}
	}
	return lastErr
}

// setAccess replaces the inbound access mode.
func setAccess(access string) func(*AppSettings) {
	return func(s *AppSettings) { s.Access = access }
}

// addOutbound allows one host, switching the app out of "no network" if that
// is where it was.
func addOutbound(host string, methods []string) func(*AppSettings) {
	return func(s *AppSettings) {
		if s.Network.Mode != NetworkOpen {
			s.Network.Mode = NetworkBroker
		}
		for i, rule := range s.Network.Allow {
			if strings.EqualFold(rule.Host, host) {
				s.Network.Allow[i].Methods = methods // re-approving replaces, never duplicates
				return
			}
		}
		s.Network.Allow = append(s.Network.Allow, AppNetworkRule{Host: host, Methods: methods})
	}
}

// grantOutbound allows one more method to a host, keeping what the host was
// already allowed.
func grantOutbound(host, method string) func(*AppSettings) {
	return func(s *AppSettings) {
		if s.Network.Mode != NetworkOpen {
			s.Network.Mode = NetworkBroker
		}
		for i, rule := range s.Network.Allow {
			if !strings.EqualFold(rule.Host, host) {
				continue
			}
			// No methods, only ever written by hand, allows every HTTP method; adding one would narrow it.
			if len(rule.Methods) == 0 || containsFold(rule.Methods, method) {
				return
			}
			s.Network.Allow[i].Methods = append(s.Network.Allow[i].Methods, method)
			return
		}
		s.Network.Allow = append(s.Network.Allow, AppNetworkRule{Host: host, Methods: []string{method}})
	}
}

// removeOutbound withdraws one host, and closes the app's network entirely
// when it was the last one — leaving broker mode with an empty list would
// read on the admin screen as "outbound is on" while nothing is reachable.
func removeOutbound(host string) func(*AppSettings) {
	return func(s *AppSettings) {
		s.Network.Allow = slices.DeleteFunc(s.Network.Allow, func(rule AppNetworkRule) bool {
			return strings.EqualFold(rule.Host, host)
		})
		if len(s.Network.Allow) == 0 && s.Network.Mode == NetworkBroker {
			s.Network.Mode = NetworkNone
		}
	}
}

// setDownload allows or blocks handing files to a browser.
func setDownload(allow bool) func(*AppSettings) {
	return func(s *AppSettings) {
		if allow {
			s.Download.Policy = "allow"
			return
		}
		s.Download.Policy = "block"
	}
}
