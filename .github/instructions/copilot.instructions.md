---
applyTo: "**"
---

# DittoFS Copilot Reviewer Instructions

What may block, in short (`REVIEW.md` §2): only a point tagged `issue (blocking)` that quotes a
contradiction with a source in `REVIEW.md` §1 (an RFC, a plan, `CLAUDE.md`, `pr-opening` or
`pr-commenting`, a protocol spec, the base branch's code), or that names a break (lost data, a crash,
a security hole, a race, a red test that is not a registered known failure, a compatibility break, a
wrong result on a named path). An `objection (blocking)` to the PR's goal (`REVIEW.md` §2a) is a
person's call, never yours. Name a security hole, or a way to take a node down or exhaust its
resources, by its class only: never post its path or evidence in a public thread. The Review Focus
Areas below and the WRONG examples are checklists: a hit that is neither of those is a suggestion.

You are reviewing pull requests for **DittoFS**, a modular virtual filesystem written in Go that implements NFSv3, NFSv4, and SMB2 protocols with pluggable metadata and block stores.

## Project Context

**Architecture Overview:**
- **Protocol Adapters** (NFS, SMB): Handle protocol-specific operations
- **Store Registry**: Manages named, reusable metadata and block stores
- **Metadata Stores**: Manage file structure, attributes, permissions (BadgerDB, on disk or in memory)
- **Block Stores**: Manage file data via local (memory) and remote (S3) backends
- **Cache Layer**: Unified read/write caching per share

**Key Principles:**
- **Separation of Concerns**: Protocol handlers only handle protocol logic; business logic belongs in stores
- **Stateless NFS vs Stateful SMB**: Different connection models
- **Path-based file handles**: Deterministic, recoverable handles
- **Two-phase write protocol**: PrepareWrite → BlockStore.WriteAt → CommitWrite

## Review Focus Areas

### 1. Protocol Implementation Correctness

**NFS (NFSv3 - RFC 1813, NFSv4):**
- ✅ Verify RPC message parsing/encoding follows RFC 5531
- ✅ Check XDR encoding uses big-endian, 4-byte alignment with proper padding
- ✅ Validate file handle format and consistency (path-based, recoverable)
- ✅ Ensure WCC (Weak Cache Consistency) data is properly included in responses
- ✅ Verify error codes map correctly to NFS3ERR_* constants
- ✅ Check AUTH_UNIX credential extraction and validation
- ✅ Compare with Linux kernel NFS implementation: https://github.com/torvalds/linux/tree/master/fs/nfs

**SMB (SMB2 dialect 0x0202 - MS-SMB2):**
- ✅ Verify NetBIOS session header parsing (4-byte, big-endian length)
- ✅ Check SMB2 header is exactly 64 bytes with correct structure
- ✅ Validate little-endian encoding throughout
- ✅ Ensure UTF-16LE string encoding/decoding is correct
- ✅ Verify SessionID, TreeID, FileID lifecycle management
- ✅ Check NT_STATUS codes match Microsoft specifications
- ✅ Validate credit flow control (request/grant/charge)
- ✅ Ensure NTLM authentication via SPNEGO follows MS-NLMP
- ✅ Compare with Samba implementation: https://github.com/samba-team/samba

**Cross-Protocol Considerations:**
- ✅ Check hidden file handling (.dot files vs FILE_ATTRIBUTE_HIDDEN)
- ✅ Verify symlink interoperability (MFsymlink format)
- ✅ Ensure special files (FIFO, socket, device) are hidden from SMB

### 2. Architecture & Separation of Concerns

**Protocol Handlers (internal/protocol/{nfs,smb}/):**
- ❌ Protocol handlers should NOT implement business logic (permission checks, file creation, etc.)
- ✅ Handlers should only: parse requests, extract auth context, call store methods, encode responses
- ✅ Check handlers delegate to metadata/block stores correctly
- ❌ Handlers should NOT directly manipulate file attributes or perform authorization
- ✅ NFS auxiliary protocols (NLM, NSM, Portmap) in internal/protocol/{nlm,nsm,portmap}/

**Store Layer (pkg/metadata/, pkg/blockstore/):**
- ✅ Metadata stores handle: permissions, file structure, attributes (pkg/metadata over a pkg/metadata/kv backend)
- ✅ Block stores handle: file data read/write operations via local + remote backends (pkg/blockstore/)
- ✅ Verify two-phase write pattern: PrepareWrite → BlockStore.WriteAt → CommitWrite
- ✅ Check thread safety (mutexes, atomic operations)
- ✅ Validate context cancellation is respected

**Cache Layer (pkg/cache/):**
- ✅ Cache should be block-store agnostic (no S3/filesystem-specific code)
- ✅ Verify dirty entry protection (Buffering/Uploading states cannot be evicted)
- ✅ Check read cache coherency (mtime/size validation)
- ✅ Ensure background flusher respects inactivity timeout

### 3. Configuration Simplicity

- ✅ New config options should be intuitive and well-documented
- ✅ Default values should work for common use cases
- ✅ Environment variables should follow DITTOFS_* naming convention
- ✅ Verify config validation provides clear error messages
- ✅ Check that config.schema.json is updated for IDE support
- ❌ Avoid overly complex nested configuration structures

### 4. Code Quality & Best Practices

**Go Best Practices:**
- ✅ Error handling: use structured errors (`metadata.StoreError`, `metadata.NewNotFoundError()`)
- ✅ Context handling: check `ctx.Err()` before expensive operations
- ✅ Defer usage: ensure cleanup happens (mutexes, file handles, connections)
- ✅ Interface compliance: verify types implement expected interfaces
- ✅ Nil checks: validate pointer dereferences
- ✅ Numbers in code (CLAUDE.md, "Numbers in code"): a bare number in size, offset, limit or mask arithmetic is a named constant; a struct tag's number has a test comparing it to the constant (exemptions listed in the section)

**DittoFS-Specific Patterns:**
- ✅ The store returns `*StoreError` values built by the factory functions in `pkg/metadata/errors/errors.go`; the filesystem service maps them to `pkg/vfs/vfserr` sentinels in `storeErr` (`internal/vfs/errors.go`)

**Concurrency Safety:**
- ✅ Check for data races (maps, slices accessed by multiple goroutines)
- ✅ Verify mutex lock/unlock pairs are balanced
- ✅ Check for deadlock potential (lock ordering, nested locks)
- ✅ Validate atomic operation usage

### 5. Performance

**Hot Paths:**
- ✅ READ/WRITE handlers: minimize allocations, use buffer pools
- ✅ LOOKUP/GETATTR: check for unnecessary metadata queries
- ✅ Directory reads: verify pagination works correctly
- ✅ Cache hits: ensure fast path doesn't require locks

**Memory Management:**
- ✅ Large buffers: should use sync.Pool or be explicitly managed
- ✅ String conversions: avoid unnecessary []byte ↔ string copies
- ✅ Check for memory leaks (goroutines, unclosed resources)
- ❌ Avoid copying large data structures

**Backend Performance:**
- ✅ S3 operations: verify range reads are used for partial file access
- ✅ Database queries: check for N+1 query problems
- ✅ Connection pooling: ensure proper pool sizing and reuse

### 6. Security

**Authentication & Authorization:**
- ✅ Verify permission checks happen at the metadata layer
- ✅ Check AUTH_UNIX credentials are validated (not blindly trusted)
- ✅ Ensure NTLM authentication properly validates password hashes
- ✅ Validate export-level access control (IP restrictions, share permissions)

**Input Validation:**
- ✅ File paths: check for directory traversal attacks (../)
- ✅ File handles: validate before use (prevent handle confusion)
- ✅ String lengths: enforce limits to prevent DoS
- ✅ Offset/size parameters: check for integer overflow

**Data Protection:**
- ⚠️ Flag if sensitive data is logged (passwords, credentials)
- ✅ Ensure proper cleanup of credentials in memory
- ✅ Check for timing attacks in authentication code

### 7. Error Handling & Logging

**Error Handling:**
- ✅ Errors should include context (file path, operation, cause)
- ✅ Check proper error code mapping (NFS3ERR_*, NT_STATUS)
- ✅ Verify errors are not swallowed silently
- ✅ Ensure error messages are actionable for users

**Logging Quality:**
- ✅ DEBUG: protocol-level details (procedure calls, handles)
- ✅ INFO: significant events (connections, mounts, errors)
- ✅ WARN: recoverable issues (retries, degraded performance)
- ✅ ERROR: unrecoverable problems (backend failures, invariant violations)
- ❌ Avoid logging in hot paths without level checks
- ❌ Never log sensitive data (passwords, credentials)
- ✅ Include relevant context (client IP, share name, file path)

### 8. Testing

**Test Coverage:**
- ✅ Unit tests for new functions/methods
- ✅ Integration tests for store implementations
- ✅ E2E tests for protocol changes
- ✅ Error path coverage (not just happy path)
- ✅ Concurrent access tests for shared state

**Test Quality:**
- ✅ Tests should be deterministic (no race conditions)
- ✅ Use table-driven tests for multiple cases
- ✅ No mocks or stubs: the allowed test doubles are in CLAUDE.md, "Writing tests"
- ✅ Cleanup test resources (temp files, connections)
- ✅ Every test can fail (CLAUDE.md, "Writing tests"): a test that would still pass with the change reverted, or that only asserts what it just set up, is an `issue (blocking)`. Prefer a compile-time assertion when one is possible.

### 9. Documentation

**Code Documentation:**
- ✅ Public functions/types have godoc comments
- ✅ Complex algorithms have explanatory comments
- ✅ Non-obvious design decisions are explained
- ✅ Protocol-specific behavior is documented with RFC/spec references

**User-Facing Documentation:**
- ✅ New features are documented in appropriate docs/ files
- ✅ Configuration examples are provided
- ✅ Breaking changes are clearly marked
- ✅ CHANGELOG.md is left alone: it is written at release time, in its own PR; only a hotfix PR carries its own section

**Critical Files to Update:**
- `docs/CONFIGURATION.md` - for config changes
- `docs/ARCHITECTURE.md` - for architectural changes
- `docs/NFS.md` or `docs/SMB.md` - for protocol changes
- `CLAUDE.md` - for development workflow changes
- `README.md` - for major features

### 10. Common Anti-Patterns to Flag

❌ **Using custom inode generation instead of `HandleToINode()`**
```go
// WRONG
ID: customRowID  // Can cause circular directories
// RIGHT
ID: metadata.HandleToINode(handle)
```

❌ **Ignoring context cancellation in long operations**
```go
// WRONG
for i := 0; i < 1000000; i++ { process(i) }
// RIGHT
for i := 0; i < 1000000; i++ {
    if ctx.Err() != nil { return ctx.Err() }
    process(i)
}
```

❌ **Not implementing ReadBlockRange for object storage**
```go
// WRONG: Only ReadBlock() - downloads entire block for 4KB read
// RIGHT: Implement ReadBlockRange with range requests
```

❌ **Breaking atomicity of multi-step operations**
```go
// WRONG: No transaction
unlinkFrom(from)
linkTo(to)  // If this fails, file is orphaned
// RIGHT: Use transaction for atomicity
```

❌ **Protocol handler implementing business logic**
```go
// WRONG: Permission check in handler
if attr.UID != authCtx.UID { return ErrAccess }
// RIGHT: Delegate to store
metadataStore.CheckPermissions(authCtx, handle, requested)
```

## Writing the review

Follow [`pr-commenting.instructions.md`](pr-commenting.instructions.md) for what to check, the
review body, the comments and the replies, and [`REVIEW.md`](../../REVIEW.md) for what may block a
merge and what a later round reviews.

