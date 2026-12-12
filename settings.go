package dbengine

import (
	"fmt"
	"runtime"
)

// Version is the version of dbengine
const Version = "0.5.0"

// VersionString is what version() answers. Clients read the start of it to
// find out which PostgreSQL they are talking to.
func VersionString() string {
	return fmt.Sprintf("PostgreSQL 13.0 (dbengine %s) on %s-%s, compiled by %s, 64-bit",
		Version, runtime.GOARCH, runtime.GOOS, runtime.Version())
}

// ServerSettings are the values that clients can read with SHOW and
// current_settings. Treat it as read only.
var ServerSettings = map[string]string{
	"server_version":                "13.0",
	"server_version_num":            "130000",
	"server_encoding":               "UTF8",
	"client_encoding":               "UTF8",
	"standard_conforming_strings":   "on",
	"datestyle":                     "ISO, MDY",
	"timezone":                      "UTC",
	"integer_datetimes":             "on",
	"intervalstyle":                 "postgres",
	"transaction_isolation":         "serializable",
	"default_transaction_isolation": "serializable",
	"transaction_read_only":         "off",
	"search_path":                   "public",
	"max_identifier_length":         "63",
	"is_superuser":                  "off",
	"application_name":              "",
	"extra_float_digits":            "3",
	"lc_collate":                    "C",
	"lc_ctype":                      "C",
	"bytea_output":                  "hex",
	"max_connections":               "100",
	"ssl":                           "off",
}
