package report

import (
	"net/url"
	"regexp"
)

var kvPassword = regexp.MustCompile(`(?i)(password\s*=\s*)('[^']*'|\S+)`)

// mysqlCreds matches the user:password@ prefix of a go-sql-driver DSN.
var mysqlCreds = regexp.MustCompile(`^([^:@/]+):([^@]*)@`)

// RedactDSN hides the password in URL-style, key=value and MySQL DSNs.
func RedactDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" && u.Host != "" {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		}
		q := u.Query()
		if q.Has("password") {
			q.Set("password", "REDACTED")
			u.RawQuery = q.Encode()
		}
		return u.String()
	}
	if kvPassword.MatchString(dsn) {
		return kvPassword.ReplaceAllString(dsn, "${1}REDACTED")
	}
	return mysqlCreds.ReplaceAllString(dsn, "${1}:REDACTED@")
}
