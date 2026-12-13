// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package company

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gitea.dev/modules/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompanyConfigKeysComplete(t *testing.T) {
	listed := map[string]bool{}
	for _, k := range companyConfigKeys {
		listed[k.Key] = true
	}
	reads := regexp.MustCompile(`(?:companySetting(?:PositiveInt)?|lookupTool|Section\("company"\)\.Key)\("([A-Z_]+)"`)
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		require.NoError(t, err)
		for _, m := range reads.FindAllSubmatch(src, -1) {
			assert.True(t, listed[string(m[1])], "%s reads [company] %s, which companyConfigKeys does not list", file, m[1])
		}
	}
}

func TestFillInstallConfig(t *testing.T) {
	cfg, err := setting.NewConfigProviderFromData("")
	require.NoError(t, err)
	FillInstallConfig(cfg, url.Values{
		"company_ai_enabled":     {"on"},
		"company_ai_api_url":     {"javascript:alert(1)"},
		"company_app_max_access": {"everyone"},
		"company_pip_index_url":  {" https://pypi.example.com/simple "},
	})
	sec := cfg.Section("company")
	assert.Equal(t, "true", sec.Key("AI_ENABLED").String())
	assert.Equal(t, "false", sec.Key("APP_DATA_ENABLED").String())
	assert.Equal(t, AccessPublic, sec.Key("APP_MAX_ACCESS").String())
	assert.Equal(t, "https://pypi.example.com/simple", sec.Key("PIP_INDEX_URL").String())
	assert.False(t, sec.HasKey("AI_API_URL"))
	assert.False(t, sec.HasKey("MAVEN_REPOSITORY_URL"))
}
