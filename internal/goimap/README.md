# goimap

This directory is a copy of [go-imap](https://github.com/emersion/go-imap) v2, the IMAP library by Simon Ser. chainmail keeps the copy here so its build does not depend on a fork. The code is MIT-licensed, and the original copyright notice is in [LICENSE](LICENSE).

## Source

- Upstream: https://github.com/emersion/go-imap
- Base version: `v2.0.0-beta.8` (commit `7ac47a9cfd9a06ff5f3bdee52d7420137f023a1e`)
- Copied from: https://github.com/jamesainslie/go-imap, branch `chainmail-extensions`, commit `9a9c520fccf6c60bfb183bb588eea9f31fe98ff7`

## Local changes

The fork adds six commits to `v2.0.0-beta.8`:

1. `0bd4e36` supports Gmail X-GM-EXT-1 and RFC 8970 PREVIEW in the client and the server. It adds the X-GM-RAW, X-GM-MSGID and X-GM-THRID search keys and the X-GM-MSGID, X-GM-THRID, X-GM-LABELS and PREVIEW fetch items.
2. `a9c732e` supports Gmail X-GM-LABELS STORE. It adds `imap.StoreGmailLabels`, `Client.StoreGmailLabels` and the optional `imapserver.SessionGmail` interface.
3. `e39a956` writes a system label that is not a valid atom as a quoted string, so a label cannot end its token or inject a command.
4. `973cfb9` reads a Gmail MESSAGE/RFC822 part that has no envelope as a basic part, instead of failing the whole FETCH response.
5. `a49d531` adds a test that pins the standard MESSAGE/RFC822 body structure.
6. `9a9c520` reports a response the client cannot parse as `imapclient.ParseError`, so callers can tell it apart from a dropped connection.

Copying the code into chainmail changed only these things:

- The import paths, from `github.com/emersion/go-imap/v2` to `github.com/yaklabco/chainmail/internal/goimap`. The root package is imported with the explicit name `imap`, because its directory is called `goimap`. In three files, gofmt moved the renamed imports below the go-message and go-sasl imports.
- The `cmd/imapmemserver` program, the CI files and the module files were left out. The `imapmemserver` package is kept, because chainmail's tests use it.

## Tests

The tests came with the code and run under `go test ./...`. The `imapclient` tests use the in-memory server by default. Set `GOIMAP_TEST_DOVECOT=1` to run them against a local Dovecot (`doveadm` on `PATH`) instead.

## Linting

golangci-lint skips this directory, as set in `.golangci.yml`. The code keeps upstream's style, which makes later changes from upstream easier to apply.

Plain `go vet ./...` reports unkeyed `message.Header` and `mail.Header` struct literals in `imapserver/message.go` and `imapserver/imapmemserver/message.go`. They come from upstream. The vet checks that `go test` runs leave this one out, so the tests still pass.
