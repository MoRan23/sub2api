package service

import (
	"context"
	"testing"
	"time"
)

var (
	benchmarkIdentityProfilesResult   *OpenAIOAuthOSProfiles
	benchmarkIdentityUserAgentResult  string
	benchmarkIdentityOriginatorResult string
	benchmarkIdentityVersionResult    string
)

// Run the same benchmark names against the before/after revisions. Only the
// ThreeOSDisplay call changes: the old response cloned stored profiles, while
// the new response projects their effective version before returning them.
func BenchmarkOpenAIIdentityVersion(b *testing.B) {
	codexCanonicalUAMu.RLock()
	previous := codexCanonicalUAResolver
	codexCanonicalUAMu.RUnlock()
	SetCodexCanonicalUserAgentResolver(func() string {
		return "codex-tui/0.174.0 (Ubuntu 24.4.0; x86_64) xterm-256color (codex-tui; 0.174.0)"
	})
	b.Cleanup(func() { SetCodexCanonicalUserAgentResolver(previous) })

	account := &Account{ID: 42, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	profiles, err := BuildOpenAIOAuthOSProfiles(account, nil)
	if err != nil {
		b.Fatal(err)
	}
	for os, profile := range profiles.Profiles {
		profile.UserAgent = "codex-tui/0.170.0 " + defaultOpenAIOAuthEnvironment(os)
		profiles.Profiles[os] = profile
	}
	ctx := context.Background()
	storedUA := profiles.Profiles[OpenAIOSWindows].UserAgent
	settings := NewSettingService(&codexVersionSettingRepoStub{values: map[string]string{
		SettingKeyOpenAICodexClientVersionSynced: "0.174.0",
	}}, nil)
	// Keep this case on the hot-cache path even during a long benchmark session.
	settings.openAICodexVersionCache.Store(&cachedOpenAICodexClientVersion{
		version: "0.174.0", expiresAt: time.Now().Add(24 * time.Hour).UnixNano(),
	})

	b.Run("ThreeOSDisplay", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkIdentityProfilesResult = OpenAIOAuthOSProfilesForDisplay(profiles)
		}
	})
	b.Run("OAuthBindAndIdentity", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			bound := withOpenAIOAuthAuthUserAgent(ctx, storedUA)
			benchmarkIdentityUserAgentResult, benchmarkIdentityOriginatorResult = OpenAIOAuthAuthIdentity(bound)
		}
	})
	b.Run("HotVersionCache", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			benchmarkIdentityVersionResult = settings.GetOpenAICodexClientVersion(ctx)
		}
	})
}
