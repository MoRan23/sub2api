package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAttributionExcludedGroupsConfig(t *testing.T) {
	c := DefaultAttributionConfig()
	require.NotNil(t, c.ExcludedGroupIDs)
	require.Empty(t, c.ExcludedGroupIDs)
	c.ExcludedGroupIDs = nil
	normalized, err := NormalizeAttributionConfig(c)
	require.NoError(t, err)
	require.NotNil(t, normalized.ExcludedGroupIDs)

	c.ExcludedGroupIDs = []int64{9, 2}
	normalized, err = NormalizeAttributionConfig(c)
	require.NoError(t, err)
	data, err := json.Marshal(normalized)
	require.NoError(t, err)
	var decoded AttributionConfig
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, c.ExcludedGroupIDs, decoded.ExcludedGroupIDs)

	legacy := DefaultAttributionConfig()
	require.NoError(t, json.Unmarshal([]byte(`{"version":1}`), &legacy))
	require.NotNil(t, legacy.ExcludedGroupIDs)
	require.False(t, legacy.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 9}}))
}

func TestAttributionExcludedGroupsRejectInvalidIDs(t *testing.T) {
	tooMany := make([]int64, 1001)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	for _, tc := range []struct {
		name string
		ids  []int64
	}{
		{"zero", []int64{0}},
		{"negative", []int64{-1}},
		{"duplicate", []int64{7, 7}},
		{"too many", tooMany},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultAttributionConfig()
			c.ExcludedGroupIDs = tc.ids
			_, err := NormalizeAttributionConfig(c)
			require.ErrorIs(t, err, ErrAttributionInvalid)
		})
	}
}

func TestAttributionExcludedGroupsRequireSoleMembership(t *testing.T) {
	c := DefaultAttributionConfig()
	c.ExcludedGroupIDs = []int64{7, 9}

	require.True(t, c.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 9}}))
	require.False(t, c.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 3}}))
	require.False(t, c.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 3}, {GroupID: 9, Priority: 20}}), "an excluded group does not protect an account with other memberships")
	require.False(t, c.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 7}, {GroupID: 9}}))
	require.False(t, c.ExcludesAutomaticChanges(nil))

	c.ExcludedGroupIDs = nil
	require.False(t, c.ExcludesAutomaticChanges([]AccountGroup{{GroupID: 9}}))
}

func TestAttributionExcludedSnapshotRoundTrip(t *testing.T) {
	protected := AttributionSnapshot{Version: 6, AutomaticChangesExcluded: true}
	data, err := json.Marshal(protected)
	require.NoError(t, err)
	var decoded AttributionSnapshot
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.True(t, decoded.AutomaticChangesExcluded)

	var legacy AttributionSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"version":6}`), &legacy))
	require.False(t, legacy.AutomaticChangesExcluded)
}
