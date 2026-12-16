// Package joboutput defines the unconditional quarantine for untrusted job output.
// There is no request, environment, pool or operator override: encoded secrets cannot
// be safely redacted from attacker-controlled output. Historical output is denied too.
package joboutput

import "errors"

func Allowed() bool { return false }

var ErrDisabled = errors.New("job output is disabled for untrusted builds")
