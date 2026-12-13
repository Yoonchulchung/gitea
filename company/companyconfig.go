// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"gitea.dev/modules/setting"
	gitea_context "gitea.dev/services/context"
)

type configKind string

const (
	configBool   configKind = "bool"
	configText   configKind = "text"
	configURL    configKind = "url"
	configChoice configKind = "choice"
)

// configKey is one [company] app.ini key. Every key the package reads is
// listed here (TestCompanyConfigKeysComplete), so the admin page can show
// all of them and the install page can ask for the ones decided up front.
type configKey struct {
	Key     string
	Kind    configKind
	Default string
	Choices []string
	// Install keys are asked on the install page. The repository and
	// organization keys are not: what they name does not exist yet.
	Install bool
}

var companyConfigKeys = []configKey{
	{Key: "CENTRAL_DEPLOY_REPO", Kind: configText},
	{Key: "PROJECT_ORG", Kind: configText, Default: "projects"},

	{Key: "AI_ENABLED", Kind: configBool, Default: "false", Install: true},
	{Key: "AI_API_URL", Kind: configURL, Install: true},
	{Key: "AI_LOG_ACCESS", Kind: configChoice, Default: AILogAccessErrors, Choices: []string{AILogAccessErrors, AILogAccessFull, AILogAccessOff}},
	{Key: "AI_MAY_RUN_STARTUP_CHECK", Kind: configBool, Default: "true"},

	{Key: "APP_MAX_ACCESS", Kind: configChoice, Default: AccessPublic, Choices: []string{AccessOrg, AccessLogin, AccessPublic}, Install: true},
	{Key: "APP_NETWORK_ALLOW_OPEN", Kind: configBool, Default: "false", Install: true},
	{Key: "ALLOW_UNSANDBOXED_APPS", Kind: configBool, Default: "false", Install: true},
	{Key: "APP_PROXY_GUARD", Kind: configBool, Default: "true"},
	{Key: "APP_PROXY_RATE_PER_MIN", Kind: configText, Default: strconv.Itoa(guardRatePerMinDefault)},
	{Key: "APP_PROXY_BURST", Kind: configText, Default: strconv.Itoa(guardBurstDefault)},
	{Key: "APP_PROXY_BAN_STRIKES", Kind: configText, Default: strconv.Itoa(guardBanStrikesDefault)},
	{Key: "APP_PROXY_BAN_MINUTES", Kind: configText, Default: strconv.Itoa(guardBanMinutesDefault)},
	{Key: "APP_PROXY_MAX_BODY_MB", Kind: configText, Default: strconv.Itoa(guardMaxBodyMBDefault)},
	{Key: "CGROUP_LIMITS", Kind: configBool, Default: "true"},
	{Key: "HOST_MEMORY_FLOOR_MB", Kind: configText, Default: strconv.Itoa(hostMemoryFloorMBDefault)},
	{Key: "ALLOW_ACCOUNT_DELETION", Kind: configBool, Default: "false"},

	{Key: "APP_DATA_ENABLED", Kind: configBool, Default: "false", Install: true},
	{Key: "APP_DATA_QUOTA_MB", Kind: configText, Default: strconv.Itoa(appDataQuotaMBDefault)},
	{Key: "APP_DATA_WARN_PCT", Kind: configText, Default: strconv.Itoa(appDataWarnPctDefault)},
	{Key: "APP_DATA_HOST_FLOOR_MB", Kind: configText, Default: strconv.Itoa(appDataHostFloorMBDefault)},
	{Key: "APP_DATA_RETENTION_DAYS", Kind: configText, Default: strconv.Itoa(appDataRetentionDaysDefault)},
	{Key: "APP_DATA_SNAPSHOT_KEEP", Kind: configText, Default: strconv.Itoa(appDataSnapshotKeepDefault)},
	{Key: "APP_DATA_ROLLBACK_MAX_DAYS", Kind: configText, Default: strconv.Itoa(appDataRollbackDaysDefault)},
	{Key: "APP_DATA_JOURNAL_MODE", Kind: configChoice, Default: "auto", Choices: []string{"auto", "wal", "truncate"}},
	{Key: "APP_DATA_MIGRATE_TIMEOUT", Kind: configText, Default: migrateTimeoutDefault.String()},
	{Key: "APP_DATA_SQL_CONSOLE", Kind: configBool, Default: "false"},

	{Key: "PIP_INDEX_URL", Kind: configURL, Install: true},
	{Key: "PIP_ALLOW_PUBLIC_INDEX", Kind: configBool, Default: "false", Install: true},
	{Key: "MAVEN_REPOSITORY_URL", Kind: configURL, Install: true},
	{Key: "MAVEN_ALLOW_PUBLIC_REPOSITORY", Kind: configBool, Default: "false", Install: true},

	{Key: "PYTHON_PATH", Kind: configText},
	{Key: "JAVA_PATH", Kind: configText},
	{Key: "MAVEN_PATH", Kind: configText},
	{Key: "BWRAP_PATH", Kind: configText},
	{Key: "PRLIMIT_PATH", Kind: configText},
}

func (k configKey) formName() string { return "company_" + strings.ToLower(k.Key) }

// InstallSettingField is one [company] input on the install page.
type InstallSettingField struct {
	Name    string
	Key     string
	Kind    configKind
	Label   string
	Help    string
	Value   string
	Checked bool
	Choices []string
}

// installSettingFields fills the install page's inputs: what was just
// posted when the page is shown again after an error, otherwise what an
// existing app.ini already says, otherwise the default.
func installSettingFields(posted url.Values) []InstallSettingField {
	var fields []InstallSettingField
	for _, k := range companyConfigKeys {
		if !k.Install {
			continue
		}
		value := companySetting(k.Key)
		if posted != nil {
			value = installFormValue(k, posted)
		}
		// A choice is rendered through Tr, which returns an unknown key as raw HTML.
		if value == "" || k.Kind == configChoice && !slices.Contains(k.Choices, value) {
			value = k.Default
		}
		locale := "company.install." + strings.ToLower(k.Key)
		fields = append(fields, InstallSettingField{
			Name:    k.formName(),
			Key:     k.Key,
			Kind:    k.Kind,
			Label:   locale,
			Help:    locale + "_help",
			Value:   value,
			Checked: value == "true",
			Choices: k.Choices,
		})
	}
	return fields
}

func installFormValue(k configKey, form url.Values) string {
	if k.Kind == configBool {
		// An unticked checkbox posts nothing, and that is an answer.
		return strconv.FormatBool(form.Has(k.formName()))
	}
	return strings.TrimSpace(form.Get(k.formName()))
}

// SetInstallData gives the install page its [company] inputs.
func SetInstallData(ctx *gitea_context.Context) {
	var posted url.Values
	if ctx.Req.Method == http.MethodPost {
		posted = ctx.Req.PostForm
	}
	ctx.Data["CompanyInstallSettings"] = installSettingFields(posted)
}

// FillInstallConfig writes the install page's [company] answers into the
// app.ini being created. Switches are written even when they match the
// default, so the file states the policy instead of leaving it implied.
func FillInstallConfig(cfg setting.ConfigProvider, form url.Values) {
	sec := cfg.Section("company")
	for _, k := range companyConfigKeys {
		if !k.Install {
			continue
		}
		value := installFormValue(k, form)
		switch {
		case k.Kind == configChoice && !slices.Contains(k.Choices, value):
			value = k.Default
		case k.Kind == configURL && value != "":
			if _, ok := safeLinkURL(value); !ok {
				// The input is type=url, so only a hand-made request gets here.
				continue
			}
		}
		if value == "" {
			sec.DeleteKey(k.Key)
			continue
		}
		sec.Key(k.Key).SetValue(value)
	}
}

// InstanceSetting is one [company] key as the admin page shows it.
type InstanceSetting struct {
	Key       string
	IsBool    bool
	On        bool
	Value     string
	IsDefault bool
}

// InstanceSettings is every [company] key with the value in force. Shown,
// never edited: these are the operator's, and some exist so that no screen
// can turn them on (docs/company/egress.md).
func InstanceSettings() []InstanceSetting {
	sandboxed, sandboxDetail := SandboxStatus()
	rows := []InstanceSetting{{Key: "SANDBOX", IsBool: true, On: sandboxed, Value: sandboxDetail}}
	for _, k := range companyConfigKeys {
		value := companySetting(k.Key)
		row := InstanceSetting{Key: k.Key, IsDefault: value == "" && k.Default != ""}
		if row.IsDefault {
			value = k.Default
		}
		switch k.Kind {
		case configBool:
			row.IsBool = true
			// As the readers parse them: a default-on key is only off when it says false.
			row.On = value == "true" || k.Default == "true" && !strings.EqualFold(value, "false")
		case configURL:
			// A mirror URL can carry credentials, so only its host is shown.
			row.Value = hostOnly(value)
		default:
			row.Value = value
		}
		rows = append(rows, row)
	}
	return rows
}
