package brokksessionwiki

import "github.com/BrokkAi/mjolnir/go/internal/core"

func Redact(s string) string { return core.RedactHistorySecrets(s) }
