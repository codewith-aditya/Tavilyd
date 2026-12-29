package api

import (
	"time"

	"github.com/astralabs/tavilyd/internal/cache"
)

// Search snapshots.
//
// A snapshot is a captured search payload replayed by date, not a second index. When
// a normal search runs, the payload that was cached is also stored under
// snap:<YYYYMMDD>:<key> for SNAPSHOT_TTL. A snapshot request reads only that key: no
// discovery, no extraction, no live page. A date with no capture answers 404 telling
// the caller to run the query on that date, which is honest about what exists instead
// of silently returning fresh web data for an eval that asked for frozen data.
//
// The key normalises the depth to "snapshot", so a query captured with any depth can
// be replayed with search_depth "snapshot" as long as the other parameters match.

func searchCacheKey(v *ValidatedSearch, version string) string {
	return cache.SearchKeyInput{
		Query: v.Query, SearchDepth: v.SearchDepth, MaxResults: v.MaxResults, Topic: v.Topic,
		TimeRange: v.TimeRange, IncludeDomains: v.IncludeDomains, ExcludeDomains: v.ExcludeDomains,
		IncludeRawContent: v.IncludeRawContent.Enabled, IncludeImages: v.IncludeImages,
		ChunksPerSource: v.ChunksPerSource, RawText: v.IncludeRawContent.Text,
		IncludeDomainsMode: v.IncludeDomainsMode, ExactMatch: v.ExactMatch,
		StartDate: v.StartDate, EndDate: v.EndDate, MaxAgeHours: v.MaxAgeHours,
		IncludeFavicon: v.IncludeFavicon, IncludePublishedDate: v.IncludePublishedDate,
		FilterByPublishedDate: v.FilterByPublishedDate, Country: v.Country, Language: v.Language,
		FilterByLanguage: v.FilterByLanguage, SafeSearch: v.SafeSearch,
		CacheVersion: version,
	}.Key()
}

func snapshotSearchKey(v *ValidatedSearch, version, id string) string {
	clone := *v
	clone.SearchDepth = "snapshot"
	clone.SnapshotID = ""
	return "snap:" + id + ":" + searchCacheKey(&clone, version)
}

// snapshotCutoff is the end of the snapshot day in UTC: a page fetched after it did
// not exist when the snapshot was taken and must not be served as part of it.
func snapshotCutoff(id string) (time.Time, bool) {
	day, err := parseSnapshotDate(id)
	if err != nil || day.IsZero() {
		return time.Time{}, false
	}
	return day.Add(24 * time.Hour), true
}
