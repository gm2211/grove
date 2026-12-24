package privatejob

// Pool is what Admit needs to know about the pool a private job names, from fleet.yaml.
type Pool struct {
	// Exists: the pool is in fleet.yaml.
	Exists bool
	// Offline: `network: offline`, so its guests reach no address at all (fleet.Pool.Offline).
	Offline bool
	// MacOS: a macOS pool. A sealed macOS VM runs one job and is deleted (internal/sandbox
	// macBackend); a sealed Linux VM runs many jobs' containers one after another, so a private
	// job's leftovers could meet a later job there.
	MacOS bool
	// ModelKnown: the model the job names is one the pool lists under `privateModels`.
	ModelKnown bool
}

// Request is what Admit needs to know about a submitted private job: which fields the caller set.
// Every field but the model, the ticket, the key and the sealed input is one grove would keep in
// the clear (the job record, dispatch meta, the payload's script), so a private job may set none.
type Request struct {
	Script, Repo, Env, Meta, Secrets, Credentials, Environment, Xcode, GPU bool
	// RetryLost: the caller asked for a rerun if the VM is lost. A rerun would need the key a
	// second time, and Keys gives it out once.
	RetryLost bool
	// TicketOK: the ticket matches TicketRE. KeyOK: the key is KeySize bytes.
	TicketOK, KeyOK bool
	// InputOK: the input is exactly one frame line (KeepOutput), at most MaxLine long.
	InputOK bool
}

// Refusal is why Admit refuses a private job, or OK. The order of the checks is part of the
// contract: spec/lean/Grove/PrivateJob.lean transcribes Admit (`admit`) and
// internal/conformance compares the two on every input.
type Refusal int

const (
	OK Refusal = iota
	NoPool
	NotOffline
	NotFreshVM
	UnknownModel
	CallerScript
	HasRepo
	HasEnv
	HasMeta
	HasSecrets
	HasCredentials
	HasEnvironment
	HasXcode
	HasGPU
	Rerun
	BadTicket
	BadKey
	BadInput
)

var refusalText = map[Refusal]string{
	OK:             "ok",
	NoPool:         "the pool doesn't exist",
	NotOffline:     "a private job runs only in a pool with network: offline",
	NotFreshVM:     "a private job runs only in a macOS pool, whose VMs run one job and are deleted",
	UnknownModel:   "the pool's privateModels doesn't list this model",
	CallerScript:   "a private job's script is grove's own; send none",
	HasRepo:        "a private job clones nothing",
	HasEnv:         "a private job takes no env: grove keeps env in the clear; put it in the sealed input",
	HasMeta:        "a private job takes no meta: grove keeps meta in the clear",
	HasSecrets:     "a private job gets no secrets",
	HasCredentials: "a private job gets no credentials",
	HasEnvironment: "a private job takes no environment",
	HasXcode:       "a private job gets no Xcode",
	HasGPU:         "a private job's GPU is its pool's; send no gpu request",
	Rerun:          "a private job is never rerun: its key is given out once",
	BadTicket:      "the ticket must be 64 lowercase hex characters",
	BadKey:         "the key must be 32 bytes",
	BadInput:       "the input must be one sealed frame line",
}

func (r Refusal) String() string { return refusalText[r] }

// Code is the refusal's name, as spec/lean/Grove/PrivateJob.lean spells it.
func (r Refusal) Code() string {
	return [...]string{"ok", "noPool", "notOffline", "notFreshVM", "unknownModel", "callerScript",
		"hasRepo", "hasEnv", "hasMeta", "hasSecrets", "hasCredentials", "hasEnvironment", "hasXcode",
		"hasGPU", "rerun", "badTicket", "badKey", "badInput"}[r]
}

// Admit decides whether a private job may run: OK, or the first rule it breaks.
func Admit(r Request, p Pool) Refusal {
	switch {
	case !p.Exists:
		return NoPool
	case !p.Offline:
		return NotOffline
	case !p.MacOS:
		return NotFreshVM
	case !p.ModelKnown:
		return UnknownModel
	case r.Script:
		return CallerScript
	case r.Repo:
		return HasRepo
	case r.Env:
		return HasEnv
	case r.Meta:
		return HasMeta
	case r.Secrets:
		return HasSecrets
	case r.Credentials:
		return HasCredentials
	case r.Environment:
		return HasEnvironment
	case r.Xcode:
		return HasXcode
	case r.GPU:
		return HasGPU
	case r.RetryLost:
		return Rerun
	case !r.TicketOK:
		return BadTicket
	case !r.KeyOK:
		return BadKey
	case !r.InputOK:
		return BadInput
	}
	return OK
}
