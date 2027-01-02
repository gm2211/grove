import ael
import ael.impl
import ael.ref

# grove's components and the dependencies between them that must never appear.
# Specify's gate runs `ael check` on this model and on .ael/control.json's injected import.

ael.Decision("broker_is_a_leaf") {
    title = "The worker broker links nothing else of grove"
    statement = "The broker depends on no other grove component."
    rationale = "The broker holds real tokens on a worker Mac. It gets entries only through its poll of the control plane, so no control-plane code, store or dispatch logic may be linked into it."
    rejected_alternatives = {
        shared_helpers = "Importing dispatch or server types into the broker would let a refactor hand it more than the poll's answer."
    }
    governs = [ref.component("broker")]
}

ael.Decision("authorization_lives_in_server") {
    title = "Only the server knows the caller"
    statement = "Dispatch, fleet and the sealed runner do not depend on the server or on the command line."
    rationale = "Who may name a secret or get a token is decided where the principal is authenticated. Dispatch only resolves what the server hands it."
    rejected_alternatives = {
        dispatch_checks_scopes = "A scope check inside dispatch would run on callers the server never authenticated."
    }
    governs = [ref.component("dispatch"), ref.component("fleet"), ref.component("sandbox"), ref.component("server")]
}

ael.Decision("dispatch_gets_tokens_through_seams") {
    title = "Dispatch never links a credential store"
    statement = "Dispatch does not depend on the credential stores; it receives tokens through the interfaces grove serve wires."
    rationale = "A token reaches a job only through the dispatch payload or the broker registry. Keeping the stores out of dispatch keeps every read of a token behind TokenFor and the caller check."
    rejected_alternatives = {
        direct_store_reads = "Reading secrets.json or github.json from dispatch would skip the caller check in the server."
    }
    governs = [ref.component("dispatch"), ref.component("stores")]
}

ael.Decision("contracts_stay_below") {
    title = "Contracts and stores sit below the services"
    statement = "Contract packages and credential stores do not depend on the services built on them."
    rationale = "config, orchard, nomad and the stores define the seams other work builds against; an upward import would make every implementation change break them."
    rejected_alternatives = {
        convenience_imports = "Reusing a server or dispatch helper from a contract package creates an import cycle in intent even where Go allows it."
    }
    governs = [ref.component("platform"), ref.component("stores")]
}

ael.Decision("setup_is_not_the_cli") {
    title = "Install steps do not depend on commands"
    statement = "Machine setup does not depend on the command line, and the server does not depend on machine setup."
    rationale = "Install steps reach the host only through Runner, and the planner is testable without cobra. The server never plans or applies host changes."
    rejected_alternatives = {
        server_runs_install = "Letting the API apply install steps would give a network caller a path to host changes."
    }
    governs = [ref.component("machine_setup"), ref.component("server")]
}

ael.Decision("signer_is_a_leaf") {
    title = "The signer links nothing else of grove"
    statement = "The signer depends on no other grove component."
    rationale = "The signer holds the key that can ship an app to people's phones. What it may sign is decided in one small package, from what grove's API and GitHub answer, so a change to dispatch, the server or a store can't widen it."
    rejected_alternatives = {
        dispatch_types = "Reusing dispatch.Job would make every new field that can change a build pass unnoticed through the signer's check."
    }
    governs = [ref.component("signer")]
}

ael.Decision("private_jobs_are_a_leaf") {
    title = "A private job's rules link nothing else of grove"
    statement = "The private-job package depends on no other grove component."
    rationale = "It decides what a private job may carry and keeps its key in memory. Linking a store, the server or dispatch into it would give a refactor a way to write a key or a frame's plaintext somewhere it is kept."
    rejected_alternatives = {
        keys_in_a_store = "Keeping private jobs' keys in one of the credential stores would put them on disk, which is the trace the design exists to avoid."
    }
    governs = [ref.component("privatejob")]
}

ael.Component("cli") {
    title = "Command line and API clients"
    statement = "Parses commands, renders output and calls the control plane's API."
}
impl.Bind(ref.component("cli")) {
    owns = [
        impl.glob("internal/rollout/**"),
        impl.glob("cmd/grove/**"),
        impl.glob("internal/cli/**"),
        impl.glob("internal/tui/**"),
        impl.glob("internal/mcp/**"),
        impl.glob("internal/apiclient/**"),
    ]
}

ael.Component("machine_setup") {
    title = "Machine setup and node agents"
    statement = "Plans and applies a role's install steps, self-update and a GPU node's own side."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("setup_is_not_the_cli")] },
    ]
}
impl.Bind(ref.component("machine_setup")) {
    owns = [
        impl.glob("internal/install/**"),
        impl.glob("internal/gpunode/**"),
        impl.glob("internal/provenance/**"),
        impl.glob("internal/wire/**"),
    ]
}

ael.Component("server") {
    title = "Control plane API"
    statement = "Authenticates each request, checks its scope and serves the API and the embedded UI."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("setup_is_not_the_cli")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("authorization_lives_in_server")] },
    ]
}
impl.Bind(ref.component("server")) {
    owns = [
        impl.glob("internal/server/**"),
        impl.glob("internal/tsauth/**"),
    ]
}

ael.Component("fleet") {
    title = "Fleet reconciliation"
    statement = "Keeps VMs, Nomad nodes and worker pause state matching fleet.yaml, and runs the kill switch's gate."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("authorization_lives_in_server")] },
    ]
}
impl.Bind(ref.component("fleet")) {
    owns = [
        impl.glob("internal/fleet/**"),
        impl.glob("internal/health/**"),
        impl.glob("internal/lintrules/**"),
        impl.glob("internal/snooze/**"),
        impl.glob("internal/cutoff/**"),
        impl.glob("internal/cloudnode/**"),
        impl.glob("internal/nomadprobe/**"),
        impl.glob("internal/sshprobe/**"),
    ]
}

ael.Component("sandbox") {
    title = "Sealed pool runner"
    statement = "Runs a sealed pool's job in a single-use VM."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("authorization_lives_in_server")] },
    ]
}
impl.Bind(ref.component("sandbox")) {
    owns = [
        impl.glob("internal/sandbox/**"),
    ]
}

ael.Component("dispatch") {
    title = "Job dispatch"
    statement = "Turns a job request into a Nomad job, follows its one copy and reruns lost attempts."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("authorization_lives_in_server")] },
        ael.Forbid(ref.component("stores")) { per = [ref.decision("dispatch_gets_tokens_through_seams")] },
    ]
}
impl.Bind(ref.component("dispatch")) {
    owns = [
        impl.glob("internal/dispatch/**"),
        impl.glob("nomad/jobs/**"),
        impl.glob("internal/artifacts/**"),
    ]
}

ael.Component("broker") {
    title = "Worker credential broker"
    statement = "Swaps a job's placeholders for real tokens on the way to fixed upstreams, on the worker."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("dispatch")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("stores")) { per = [ref.decision("broker_is_a_leaf")] },
        ael.Forbid(ref.component("platform")) { per = [ref.decision("broker_is_a_leaf")] },
    ]
}
impl.Bind(ref.component("broker")) {
    owns = [
        impl.glob("internal/broker/**"),
    ]
}

ael.Component("stores") {
    title = "Credential stores"
    statement = "Hold operator-armed credentials, named secrets and grove's Nomad CA on disk, mode 0600."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("dispatch")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("broker")) { per = [ref.decision("contracts_stay_below")] },
    ]
}
impl.Bind(ref.component("stores")) {
    owns = [
        impl.glob("internal/gitauth/**"),
        impl.glob("internal/registryauth/**"),
        impl.glob("internal/secrets/**"),
        impl.glob("internal/secfile/**"),
        impl.glob("internal/pki/**"),
    ]
}

ael.Component("platform") {
    title = "Contracts and adapters"
    statement = "Config, the Orchard and Nomad client seams, GPU shapes, the owner's signed orders, the local socket and the allow-list syntax every other package builds against."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("dispatch")) { per = [ref.decision("contracts_stay_below")] },
        ael.Forbid(ref.component("broker")) { per = [ref.decision("contracts_stay_below")] },
    ]
}
impl.Bind(ref.component("platform")) {
    owns = [
        impl.glob("internal/config/**"),
        impl.glob("internal/orchard/**"),
        impl.glob("internal/nomad/**"),
        impl.glob("internal/compute/**"),
        impl.glob("internal/grant/**"),
        impl.glob("internal/ownerkey/**"),
        impl.glob("internal/localsock/**"),
    ]
}

ael.Component("privatejob") {
    title = "Private jobs"
    statement = "Seals a private job's frames, holds its key in memory until it is taken once, and decides what a private job may carry."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("dispatch")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("broker")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("stores")) { per = [ref.decision("private_jobs_are_a_leaf")] },
        ael.Forbid(ref.component("platform")) { per = [ref.decision("private_jobs_are_a_leaf")] },
    ]
}
impl.Bind(ref.component("privatejob")) {
    owns = [
        impl.glob("internal/privatejob/**"),
    ]
}

ael.Component("signer") {
    title = "App signer"
    statement = "Holds the App Store Connect key and uploads only listed apps that a grove job built from a merged commit."
    forbids = [
        ael.Forbid(ref.component("cli")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("machine_setup")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("server")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("fleet")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("sandbox")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("dispatch")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("broker")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("stores")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("platform")) { per = [ref.decision("signer_is_a_leaf")] },
        ael.Forbid(ref.component("privatejob")) { per = [ref.decision("signer_is_a_leaf")] },
    ]
}
impl.Bind(ref.component("signer")) {
    owns = [
        impl.glob("internal/signer/**"),
    ]
}

ael.Component("ui") {
    title = "Web panel"
    statement = "The React panel the control plane embeds."
}
impl.Bind(ref.component("ui")) {
    owns = [
        impl.glob("ui/**"),
    ]
}

ael.Component("tooling") {
    title = "Build and conformance tooling"
    statement = "The UI embed stub, the helpers conformance tests share, the mutant runner, the test report converter, the state round-trip check, the images' formal tool pins and the lint config for JavaScript outside ui/."
}
impl.Bind(ref.component("tooling")) {
    owns = [
        impl.glob("scripts/embed.go"),
        impl.glob("images/formal-tools/embed.go"),
        impl.glob("images/formal-tools/*.py"),
        impl.glob("internal/conformance/**"),
        impl.glob("internal/statecompat/**"),
        impl.glob("spec/*.py"),
        impl.glob("eslint.config.mjs"),
    ]
}
