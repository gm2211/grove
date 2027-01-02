## ADDED Requirements

### Requirement: S28 A local socket answers only its own users

A Unix socket grove listens on SHALL close, unread, a connection from any user the kernel does not
report as one of those allowed, whatever the file's mode, and SHALL replace only a stale socket, never
another file. A request on the API's socket SHALL still need a bearer token.

- Verify: test TestListen_OnlyAllowedUsersConnect
- Verify: test TestListen_ReplacesOnlyAStaleSocket
- Verify: test TestLocalSocketNeedsAToken
- Implementation: internal/localsock/localsock.go
- Implementation: internal/localsock/peer_darwin.go
- Implementation: internal/localsock/peer_linux.go
- Implementation: internal/localsock/peer_other.go
- Implementation: internal/server/localsock.go
- Implementation: internal/cli/serve.go
- Test-source: internal/localsock/localsock_test.go
- Test-source: internal/server/localsock_test.go

#### Scenario: Another account on the Mac connects

- **WHEN** a user who is not allowed opens the socket
- **THEN** the connection is closed before any request is read
