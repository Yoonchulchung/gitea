// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	repo_model "gitea.dev/models/repo"
	user_model "gitea.dev/models/user"
	"gitea.dev/modules/json"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/templates"
	"gitea.dev/services/context"
)

const (
	tplAdminApp     templates.TplName = "company/admin_app"
	tplAdminAppLogs templates.TplName = "company/admin_app_logs"
)

// windowFor turns the "?range=" picker into a start time. Bounded by the
// metrics retention period — offering a window with no data behind it just
// produces an empty chart nobody can explain.
func windowFor(value string) (time.Time, string) {
	switch value {
	case "1h":
		return time.Now().Add(-time.Hour), "1h"
	case "7d":
		return time.Now().AddDate(0, 0, -7), "7d"
	case "30d":
		return time.Now().AddDate(0, 0, -metricsRetentionDays), "30d"
	default:
		return time.Now().Add(-24 * time.Hour), "24h"
	}
}

// chartPoint is one plotted sample. Times are milliseconds because that is
// what chart.js's time scale expects.
type chartPoint struct {
	T        int64   `json:"t"`
	Requests int     `json:"requests"`
	Errors   int     `json:"errors"`
	P95      int     `json:"p95"`
	MemMB    float64 `json:"memMB"`
	CPU      float64 `json:"cpu"`
	DataMB   float64 `json:"dataMB"`
	Users    int     `json:"users"`
}

// chartAnnotation marks an event on the time axis — a deploy, a rollback, a
// forced stop.
//
// This is the single most useful thing on the page: without it an admin has
// to hold the deploy history in their head while reading the graph to answer
// "did this get worse after the last deploy?". With it, the answer is
// visible.
type chartAnnotation struct {
	T     int64  `json:"t"`
	Label string `json:"label"`
	Bad   bool   `json:"bad"`
}

// buildChartData renders the payload as JSON text for embedding in a page;
// buildChartPayload returns the same values for an endpoint that marshals
// them itself.
func buildChartData(ctx *context.Context, buckets []MetricsBucket, st *AppState) (string, string) {
	points, annotations := buildChartPayload(ctx, buckets, st)
	pointsJSON, _ := json.Marshal(points)
	annotationsJSON, _ := json.Marshal(annotations)
	return string(pointsJSON), string(annotationsJSON)
}

func buildChartPayload(ctx *context.Context, buckets []MetricsBucket, st *AppState) ([]chartPoint, []chartAnnotation) {
	points := make([]chartPoint, 0, len(buckets))
	for _, b := range buckets {
		points = append(points, chartPoint{
			T:        b.T * 1000,
			Requests: b.Req.Total,
			Errors:   b.Req.S5xx,
			P95:      b.RT.P95,
			MemMB:    b.Mem.Max / (1 << 20),
			CPU:      b.CPU.Avg,
			DataMB:   float64(b.DataBytes) / (1 << 20),
			Users:    b.Users,
		})
	}
	annotations := make([]chartAnnotation, 0, len(st.History))
	for _, h := range st.History {
		label, bad := historyLabel(h)
		if label == "" {
			continue
		}
		// Resolved here rather than in the chart script, which has no locale.
		annotations = append(annotations, chartAnnotation{T: h.At * 1000, Label: ctx.Locale.TrString(label), Bad: bad})
	}
	return points, annotations
}

// historyLabel names an event for the chart, as a locale key. Returns ""
// for events not worth a line — a chart striped with markers is as
// unreadable as one with none. The template resolves the key, because the
// chart script has no locale of its own.
func historyLabel(h AppHistoryEntry) (string, bool) {
	switch {
	case h.Reason == ReasonRolledBack:
		return "company.chart.event.rolled_back", true
	case h.Reason == ReasonOOM:
		return "company.chart.event.oom", true
	case h.Reason == ReasonCPU:
		return "company.chart.event.cpu", true
	case h.Reason == ReasonHostMemory:
		return "company.chart.event.host_memory", true
	case h.Reason == ReasonDataFull:
		return "company.chart.event.data_full", true
	case h.Status == AppStateFailed:
		return "company.chart.event.failed", true
	case h.Status == AppStateSuspended:
		return "company.chart.event.suspended", true
	case h.Status == AppStateRunning && h.SHA != "":
		return "company.chart.event.deployed", false
	default:
		return "", false
	}
}

// adminAppContext resolves the app named in the URL, or writes a 404.
func adminAppContext(ctx *context.Context) (*AppState, *repo_model.Repository, bool) {
	owner := ctx.PathParam("owner")
	name := ctx.PathParam("repo")
	ref, known := LookupApp(owner, name)
	if !known {
		// Not every repo is an app, but an admin who followed a link here
		// expects a page, so fall back to the raw names rather than 404ing on
		// a repo that simply has never deployed.
		ref = AppRef{Owner: owner, Repo: name}
	}
	st := LoadAppState(ref.Owner, ref.Repo)
	// A missing repository is shown, not hidden: a renamed department repo
	// orphans its app, which keeps running at the old URL, and this page is
	// where that gets noticed.
	repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, ref.Owner, ref.Repo)
	if err != nil {
		repo = nil
	}
	return st, repo, true
}

// AdminApp is the per-app dashboard: state, controls, metrics, history.
func AdminApp(ctx *context.Context) {
	st, repo, ok := adminAppContext(ctx)
	if !ok {
		return
	}
	since, window := windowFor(ctx.FormString("range"))
	buckets := LoadMetrics(st.Owner, st.Repo, since)
	summary := SummarizeMetrics(buckets)
	points, annotations := buildChartData(ctx, buckets, st)

	settings := SettingsFor(st.Owner, st.Repo)
	sandboxed, sandboxDetail := SandboxStatus()
	limitsOK, limitsDetail := LimitsStatus()

	envNames, envVersion, envErr := AppEnvNames(st.Owner, st.Repo)

	ctx.Data["Title"] = st.Owner + "/" + st.Repo
	ctx.Data["App"] = st
	// An admin needs three things about a failure, and the page showed none
	// of them: the classified cause, the raw detail behind it, and what the
	// department is being told — because "why is my app broken" arrives as a
	// question about that sentence, not about the log.
	cause := DepartmentCause(st)
	ctx.Data["Cause"] = cause
	ctx.Data["Finding"] = LogFindingFor(st, cause)
	ctx.Data["AppRepo"] = repo
	ctx.Data["Settings"] = settings
	ctx.Data["Summary"] = summary
	ctx.Data["Window"] = window
	ctx.Data["ChartPoints"] = points
	ctx.Data["ChartAnnotations"] = annotations
	ctx.Data["MemoryLimitMB"] = settings.Limits.MemoryMB
	// The same reading the repository sidebar shows, so the two screens
	// agree; the peak over the chart's window sits beside it, labelled.
	ctx.Data["MemoryNowMB"] = CurrentMemoryMB(st.Owner, st.Repo)
	// A stop the platform made itself: the sentence with the numbers is
	// what the operator opened this page for, so it is in the open rather
	// than behind the raw-detail fold.
	ctx.Data["PlatformStop"] = slices.Contains([]string{ReasonOOM, ReasonCPU, ReasonHostMemory, ReasonDataFull, ReasonTmpFull, ReasonCrashLoop}, st.Reason)
	ctx.Data["CPUPercent"] = settings.Limits.CPUPercent
	if usage, ok := AppDataUsageFor(ctx, st.Owner, st.Repo); ok {
		ctx.Data["DataUsage"] = usage
	}
	ctx.Data["Sandboxed"] = sandboxed
	ctx.Data["SandboxDetail"] = sandboxDetail
	ctx.Data["LimitsEnforced"] = limitsOK
	ctx.Data["LimitsDetail"] = limitsDetail
	// Whether the host can measure usage at all, as opposed to whether any
	// sample happens to exist yet — a blank means different things.
	samplingOK, samplingWhy := ResourceSamplingAvailable()
	ctx.Data["ResourceSamplingAvailable"] = samplingOK
	// A key, resolved here: the sampler runs with no reader and so no language.
	ctx.Data["ResourceSamplingWhy"] = ctx.Locale.TrString(samplingWhy)
	// What this app may install, split by where the permission came from: the
	// platform's own stack is the same for everyone and is not this app's
	// decision, while allowExtra is what an admin approved for this app
	// specifically and is the list worth reviewing.
	ctx.Data["HistoryRows"] = describeHistory(st.History)
	ctx.Data["BasePackages"] = settings.BasePackages
	ctx.Data["SharedAllow"] = settings.Dependencies.Allow
	ctx.Data["ApprovedExtra"] = settings.Dependencies.AllowExtra
	// What the running release actually has, which is not the same question:
	// policy changes without the app being rebuilt.
	ctx.Data["InstalledPackages"] = InstalledPackages(st.Owner, st.Repo)
	// What the last build could not install. Offered for approval right here:
	// these are dependencies no department can name, so there is no form they
	// could raise to ask for them.
	ctx.Data["MissingPackages"] = st.MissingPackages
	ctx.Data["AccessOptions"] = accessOptionsFor(settings.Access, AccessPublic)
	ctx.Data["OutboundRules"] = settings.Network.Allow
	ctx.Data["NetworkMode"] = settings.Network.Mode
	// Policy is not enforcement. Stated separately so an operator deciding
	// whether this app may handle real data is not reading a guarantee the
	// host is not providing.
	ctx.Data["NetworkEnforced"], ctx.Data["NetworkUnenforcedWhy"] = NetworkEnforced()
	ctx.Data["DownloadAllowed"] = settings.Download.Policy == "allow"
	ctx.Data["EnvNames"] = envNames
	ctx.Data["EnvVersion"] = envVersion
	ctx.Data["EnvError"] = envErr
	// A running process whose env predates the last save is using stale
	// values, and nothing about the app makes that visible from outside.
	ctx.Data["EnvRestartRequired"] = st.Actual == AppStateRunning && envVersion != st.EnvVersionRunning
	ctx.Data["AppURL"] = setting.AppSubURL + appURL(st.Owner, st.Repo)
	ctx.Data["AdminAppLink"] = setting.AppSubURL + "/-/admin/company-deploys/" + st.Owner + "/" + st.Repo
	// What the field falls back to when it is left empty, shown as its
	// placeholder so the instance default is visible without being typed.
	ctx.Data["DefaultDataQuotaMB"] = companySettingPositiveInt("APP_DATA_QUOTA_MB", appDataQuotaMBDefault)
	ctx.Data["MaxDataQuotaMB"] = maxDataQuotaMB
	if repo != nil {
		owners := []*user_model.User{ctx.Doer}
		if org, err := ProjectOrg(ctx); err == nil {
			owners = append(owners, org.AsUser())
		}
		ctx.Data["CopyOwners"] = owners
		ctx.Data["CopyName"] = repo.Name + "-copy"
	}
	ctx.Data["DeployApprovalOff"] = currentDeployApprovalPolicy(ctx).WaivedBy != nil
	ctx.Data["OutboundFree"] = freeOutboundGrantor(ctx) != nil
	ctx.HTML(http.StatusOK, tplAdminApp)
}

// AdminAppLogs shows raw app output, with a search box.
//
// Admin-only, deliberately. An app prints whatever it prints, which for a
// department app can include the data it processes — so this is not
// something to hand to the whole department. They get a classified cause
// instead (docs/company/app-platform.md).
func AdminAppLogs(ctx *context.Context) {
	st, repo, ok := adminAppContext(ctx)
	if !ok {
		return
	}
	query := LogQuery{
		Text:   ctx.FormString("q"),
		Regexp: ctx.FormBool("regexp"),
		Limit:  ctx.FormInt("limit"),
		File:   ctx.FormString("file"),
		Before: ctx.FormInt("before"),
	}
	setLogPagingData(ctx, query, AppLogFiles(st.Owner, st.Repo))
	lines, truncated, err := ReadAppLogs(st.Owner, st.Repo, query)

	// A filter over what was read, not another search: the patterns are the
	// platform's (company/logclass.go), so a department does not have to know
	// what a traceback or an access line looks like to pick one out.
	view := logView(ctx)
	// Counted before the filter, not after: the number on the toggle says how
	// many failures are in the log, and computing it from the already-filtered
	// list would make it say "how many of the lines I am showing are errors",
	// which is always all of them.
	errorCount := len(ErrorLines(lines))
	ctx.Data["LogFinding"] = explainedFailure(lines)
	lines = FilterLines(lines, view)
	ctx.Data["LogView"] = view
	ctx.Data["ErrorCount"] = errorCount
	ctx.Data["AIEnabled"] = AIEnabled() && AIConfiguredFor(ctx, ctx.Doer.ID)

	ctx.Data["Title"] = st.Owner + "/" + st.Repo + " logs"
	ctx.Data["App"] = st
	ctx.Data["AppRepo"] = repo
	ctx.Data["Lines"] = lines
	ctx.Data["Truncated"] = truncated
	ctx.Data["Query"] = query.Text
	ctx.Data["UseRegexp"] = query.Regexp
	if err != nil {
		// A bad regexp is a user mistake, not a server error — say so and
		// keep the form on screen.
		ctx.Data["SearchError"] = err.Error()
	}
	ctx.Data["AdminAppLink"] = setting.AppSubURL + "/-/admin/company-deploys/" + st.Owner + "/" + st.Repo
	ctx.HTML(http.StatusOK, tplAdminAppLogs)
}

// AdminAppControl performs one lifecycle action as an administrator.
//
// Admins get the platform-protection verbs (suspend/resume/remove) on top of
// the ones a department has. The department's own start/stop lives on a
// different route with a different check — see company/app_control.go.
func AdminAppControl(ctx *context.Context) {
	owner := ctx.PathParam("owner")
	name := ctx.PathParam("repo")
	verb := ctx.PathParam("verb")
	actor := ctx.Doer.Name

	var err error
	switch verb {
	case "start":
		err = startAppAs(owner, name, actor, true)
	case "stop":
		err = StopApp(owner, name, actor, true)
	case "restart":
		err = RestartApp(owner, name, true)
	case "suspend":
		err = SuspendApp(owner, name, actor, ctx.FormString("reason"))
	case "resume":
		err = ResumeApp(owner, name, actor)
	case "rollback":
		err = RollbackApp(owner, name, actor)
	case "redeploy":
		err = RedeployApp(owner, name, actor, true)
	case "remove":
		err = RemoveApp(ctx, owner, name, actor)
	case "cancel-deploy":
		err = CancelStuckDeploy(owner, name, actor)
	default:
		ctx.HTTPError(http.StatusBadRequest, "unknown action")
		return
	}

	if err != nil {
		// The administrator's own voice, and the raw error when nothing was
		// written for them. A department gets DepartmentSafeError instead —
		// safe to show is not the same as addressed to the reader
		// (company/usererror.go).
		ctx.Flash.Error(AdminErrorL(ctx.Locale, err))
	} else {
		ctx.Flash.Success(ctx.Locale.TrString("company.flash.done", verb))
	}
	if verb == "remove" {
		ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys")
		return
	}
	ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + name)
}

// AdminAppMetrics serves the chart data on its own, so the range picker can
// swap it without reloading the page.
func AdminAppMetrics(ctx *context.Context) {
	owner := ctx.PathParam("owner")
	name := ctx.PathParam("repo")
	if _, known := LookupApp(owner, name); !known {
		ctx.JSON(http.StatusNotFound, map[string]string{"error": "unknown app"})
		return
	}
	since, _ := windowFor(ctx.FormString("range"))
	st := LoadAppState(owner, name)
	buckets := LoadMetrics(owner, name, since)
	points, annotations := buildChartPayload(ctx, buckets, st)
	summary := SummarizeMetrics(buckets)

	ctx.JSON(http.StatusOK, map[string]any{
		"points":      points,
		"annotations": annotations,
		"summary": map[string]any{
			"requests":  summary.Requests,
			"users":     summary.Users,
			"errorRate": strconv.FormatFloat(summary.ErrorRate, 'f', 2, 64),
			"p95":       summary.P95,
			"memMaxMB":  summary.MemMaxMB,
			"blocked":   summary.Blocked,
		},
	})
}

// AdminApprovePackages grants packages to one app straight from its page.
//
// Takes both the checked suggestions and a free-text field: the suggestions
// cover the case this exists for — a dependency the build discovered that
// nobody can request — and the field covers the admin who already knows what
// is needed and does not want to wait for a form to propose it.
func AdminApprovePackages(ctx *context.Context) {
	owner, repo := ctx.PathParam("owner"), ctx.PathParam("repo")

	// ParseForm, then read the map directly.
	//
	// Not ctx.FormStrings: it calls ParseMultipartForm, which parses the body
	// correctly and *then* returns "Content-Type isn't multipart/form-data"
	// for an ordinary form — and FormStrings discards the values it just
	// parsed on that error. And not ctx.Req.Form on its own either, which is
	// nil until something asks for a field. Either way the approval saw an
	// empty selection and refused a request that had two packages ticked.
	if err := ctx.Req.ParseForm(); err != nil {
		ctx.Flash.Error(ctx.Locale.TrString("company.flash.form_unreadable"))
		ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + repo)
		return
	}
	names := slices.Clone(ctx.Req.Form["package"])
	extra, problems := ParseBasePackages(ctx.Locale, ctx.FormString("extra"))
	if len(problems) > 0 {
		ctx.Flash.Error(strings.Join(problems, " / "))
		ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + repo)
		return
	}
	names = append(names, extra...)

	if err := ApproveAppPackages(ctx, ctx.Doer, owner, repo, names); err != nil {
		ctx.Flash.Error(AdminErrorL(ctx.Locale, err))
	} else {
		// Says what it did and what it did not: apps.yml is policy, and an
		// environment is built once, so nothing changes for the running app
		// until it is built again.
		ctx.Flash.Success(ctx.Locale.TrString("company.flash.approved", strings.Join(names, ", ")))
	}
	ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + repo)
}

// AdminRevokePackage removes one approved package from this app.
func AdminRevokePackage(ctx *context.Context) {
	owner, repo := ctx.PathParam("owner"), ctx.PathParam("repo")
	name := ctx.FormString("package")
	if err := RevokeAppPackage(ctx, ctx.Doer, owner, repo, name); err != nil {
		ctx.Flash.Error(AdminErrorL(ctx.Locale, err))
	} else {
		ctx.Flash.Success(ctx.Locale.TrString("company.flash.revoked", name))
	}
	ctx.Redirect(ctx.FormString("redirect_to", setting.AppSubURL+"/-/admin/company-deploys/"+owner+"/"+repo))
}

// AdminDeployVersion builds and activates a commit chosen from the history.
func AdminDeployVersion(ctx *context.Context) {
	owner, repo := ctx.PathParam("owner"), ctx.PathParam("repo")
	if err := DeployVersion(ctx, owner, repo, ctx.FormString("sha"), ctx.Doer.Name, true); err != nil {
		ctx.Flash.Error(AdminErrorL(ctx.Locale, err))
	} else {
		// Says what is about to happen rather than that it has: the build runs
		// in the background and the health check decides whether it goes live.
		ctx.Flash.Success(ctx.Locale.TrString("company.flash.version_deploying"))
	}
	ctx.Redirect(setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + repo + "/history")
}

// AdminSetNetwork applies an admin's direct inbound/outbound change.
//
// Deliberately one handler with an explicit verb rather than four routes: the
// four operations differ only in which field they touch, and a shared entry
// point keeps the audit line and the redirect from drifting apart between
// them.
func AdminSetNetwork(ctx *context.Context) {
	owner, repo := ctx.PathParam("owner"), ctx.PathParam("repo")
	back := setting.AppSubURL + "/-/admin/company-deploys/" + owner + "/" + repo

	var (
		subject string
		mutate  func(*AppSettings)
		// note says what was actually applied, where that differs from what
		// was typed.
		note string
	)
	switch ctx.FormString("what") {
	case "access":
		access := ctx.FormString("access")
		if _, known := accessRank[access]; !known {
			ctx.Flash.Error(ctx.Locale.TrString("company.err.unknown_access"))
			ctx.Redirect(back)
			return
		}
		if accessWiderThanCeiling(access) {
			ctx.Flash.Error(ctx.Locale.TrString("company.err.access_over_ceiling", access, MaxAppAccess()))
			ctx.Redirect(back)
			return
		}
		subject, mutate = "set access to "+access, setAccess(access)

	case "outbound-add":
		host, ok := normalizeOutboundHost(ctx.FormString("host"))
		if !ok {
			ctx.Flash.Error(ctx.Locale.TrString("company.flash.bad_host"))
			ctx.Redirect(back)
			return
		}
		methods := parseMethods(ctx.FormString("methods"))
		if slices.Contains(methods, outboundTCP) && !strings.Contains(host, ":") {
			ctx.Flash.Error(ctx.Locale.TrString("company.flash.tcp_needs_port"))
			ctx.Redirect(back)
			return
		}
		subject, mutate = "allow outbound to "+host, addOutbound(host, methods)
		// Said back, because what was applied is not always what was typed: a
		// pasted URL becomes a host, and the rule opens the whole site rather
		// than the one page.
		note = " " + ctx.Locale.TrString("company.flash.host_opened", host) + " " + ctx.Locale.TrString(outboundEvidence(host))

	case "outbound-remove":
		host := strings.TrimSpace(ctx.FormString("host"))
		subject, mutate = "withdraw outbound to "+host, removeOutbound(host)

	case "download":
		allow := ctx.FormString("allow") != ""
		subject, mutate = "block file downloads", setDownload(false)
		if allow {
			subject, mutate = "allow file downloads", setDownload(true)
		}

	default:
		ctx.HTTPError(http.StatusBadRequest, "unknown action")
		return
	}

	what := ctx.FormString("what")
	err := SetAppNetworkPolicy(ctx, ctx.Doer, owner, repo, subject, mutate)
	if err == nil && what == "access" {
		// The page promises the administrator decides both ways; a department's
		// earlier narrowing would otherwise keep winning over this choice.
		err = clearDepartmentAccess(owner, repo, ctx.Doer.Name, ctx.FormString("access"))
	}
	if err != nil {
		ctx.Flash.Error(AdminErrorL(ctx.Locale, err))
	} else {
		// The broker reads policy per request, but an app started without
		// outbound has none and no network to reach it with.
		if what == "outbound-add" && IsAppRunning(owner, repo) && !brokerRunning(owner, repo) {
			if err := RestartApp(owner, repo, true); err != nil {
				note += " " + ctx.Locale.TrString("company.flash.policy_restart_note")
			} else {
				note += " " + ctx.Locale.TrString("company.flash.policy_restarted")
			}
		}
		ctx.Flash.Success(ctx.Locale.TrString("company.flash.policy_changed") + note)
	}
	ctx.Redirect(back)
}

// normalizeOutboundHost turns what someone typed into the host the rule needs.
//
// A full URL is accepted and reduced to its host, because pasting one is what
// a person naturally does — they have the site open in another tab. The rule
// is per host either way: the broker matches on host, so keeping the path
// would read on this screen as though the rest of the site were still closed
// when it is not. What was applied is said back for that reason.
//
// A port is kept: the broker connects to it, and no port means 443. Anything
// that is still not a hostname is refused rather than silently ignored.
func normalizeOutboundHost(raw string) (string, bool) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", false
	}
	defaultPort := ""
	if scheme, rest, found := strings.Cut(host, "://"); found {
		// A scheme this platform cannot reach is not salvaged into a hostname
		// — "ftp" would have become the host, granting something nobody asked for.
		switch strings.ToLower(scheme) {
		case "http", "https":
		case "ldap":
			defaultPort = "389"
		case "ldaps":
			defaultPort = "636"
		default:
			return "", false
		}
		host = rest
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	port := ""
	if h, p, err := net.SplitHostPort(host); err == nil {
		host, port = h, p
	}
	host = strings.TrimSuffix(host, ".")
	if !validOutboundHost(host) {
		return "", false
	}
	if port == "" {
		port = defaultPort
	}
	if port == "" {
		return host, true
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return net.JoinHostPort(host, port), true
}

// validOutboundHost accepts a hostname and nothing else.
//
// A scheme, a path or a wildcard would be silently ignored by the broker
// while reading on this screen as though it had been applied, which is worse
// than refusing it.
func validOutboundHost(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.' || r == '-':
		default:
			return false
		}
	}
	return !strings.HasPrefix(host, ".") && !strings.HasPrefix(host, "-")
}

// parseMethods normalises the HTTP methods an outbound rule allows.
func parseMethods(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if method := strings.ToUpper(strings.TrimSpace(part)); method != "" {
			out = append(out, method)
		}
	}
	if len(out) == 0 {
		// Least privilege by default: reading is what almost every internal
		// integration needs, and writing is a separate decision.
		return []string{"GET"}
	}
	return out
}
