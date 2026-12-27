# Reload the Orchard controller in the launchd domain it runs in

## Why

On a control plane whose account has no screen session, launchd runs grove's agents in user/<uid> and
answers "Domain does not support specified action" for gui/<uid>. grove asked only gui/<uid>, took the
error for "not loaded", rewrote the plist and never reloaded the controller, so a private pool never
got its folder rule. `grove doctor` left its controller check out for the same reason.

## What Changes

- The controller is looked up in gui/<uid>, then user/<uid>, and reloaded where it was found.
- A controller that runs in user/<uid> gets `LimitLoadToSessionType: [Background]` in its plist.
  Without it launchd takes the agent for the screen session's only and refuses to load it there (error
  5, tried on a live Mac with a dummy job). `grove install` renders the same plist.
- If launchd refuses the new plist, grove loads the arguments that were running again, instead of
  leaving the fleet with no controller.

## Impact

- `orchardunit.go`, `controllerheal.go`, `controlplane.go` and `render.go` in `internal/install`; requirement F7 in
  `private-jobs`.
