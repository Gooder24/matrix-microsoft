//go:build !sqlite_fts5

package bridge

// Weft's archive.db keeps a full-text index (fts5) that triggers fill on every insert into messages, and
// mattn/go-sqlite3 has fts5 only with the build tag: build and test with -tags sqlite_fts5 (GOFLAGS in CI, sync.sh
// and Weft's tools/deploy-microsoft). Without it the Outlook import fails on the live archive with "no such module:
// fts5".
var _ = buildWithTagSqliteFts5
