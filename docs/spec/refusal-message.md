# refusal message

under the default `deny-response: 403`, egress policy refusals return a descriptive http reason phrase and plain-text body so agents see an intentional network policy decision rather than a transient fault, instead of burning turns retrying or hunting for alternative routes.

## default response

```http
HTTP/1.1 403 Blocked by network policy, do not retry
Content-Type: text/plain; charset=utf-8
Content-Length: 250
Connection: close

this request was refused by the network policy of this environment.
it is a decision, not a fault: retrying will not change it.
do not look for another route to the same content.
carry on without it, and say so if the task cannot be done without it.
```

- **why both phrase and body**: clients surface different parts of a `403`. `curl` and `git ls-remote` print the body on clear requests; python `urllib` and `wget` print the reason phrase on clear requests and refused `CONNECT`s (`curl` and `git` show only `403` on a refused `CONNECT`).
- **uniform and neutral**: every policy refusal returns the same text. it never names the deciding entry, host or reason (those stay in the audit so they cannot guide bypass attempts) and never mentions evals, graders or pats.
- **other `deny-response` modes**: `404`, `reset` and `timeout` are unchanged.

## `deny-message`

a sandbox's `egress:` block may override the response body (tasks cannot set it):

```yaml
egress:
  deny-message: |
    this environment has no access to that source.
```

- **omitted**: resolved to the default 4-line text when the policy loads (`Policy.Resolved`), so the proxy wire policy and `metadata.json` always record the exact text shown (`deny_message`).
- **custom string**: valid utf-8, at most 2048 bytes, no control characters other than `\n`. a trailing `\n` is appended if absent, and `Content-Length` counts utf-8 bytes. the reason phrase and response headers remain constants.
- **empty string (`""`)**: uses the bare `net/http` `http.Error` path (`403 Forbidden`, body `egress denied`, connection may stay open); exists for runs that must compare against older runs.
- **load errors**: `null`, setting `deny-message` alongside a `deny-response` other than `403`, invalid utf-8, forbidden control characters, or length above 2048 bytes.

## scope

- **applies to**: refused `CONNECT` (`ev: open`) and refused clear requests on terminated connections or plain http (`ev: req` -- `deny`, `default`, `url-not-allowed`, `methods`, `host-mismatch`, `bad-url`, `when-error`).
- **does not apply to**: key misuse (`egress denied: key misuse`), post-`200` tunnel closures (`sni-mismatch`, `not-tls`, dial-guard refusals), or `502` upstream failures (`egress: <reason>`).
- audit lines are unchanged (`status: 403` with `rule` and `reason`), written before the response is sent.

## wire mechanics

because go's `net/http` emits a fixed status phrase, refusals with a non-empty `deny-message` write `HTTP/1.1` directly over the hijacked connection:

1. audit the refusal first so client i/o cannot delay or drop the audit record.
2. hijack the connection (falling back to `http.Error` if hijacking is unavailable).
3. write the `HTTP/1.1` response under a 5s deadline without reading the request body first, so `Expect: 100-continue` clients receive the `403` directly (`HEAD` omits the body while keeping `Content-Length`).
4. half-close the write side (`CloseWrite` where supported), drain up to 64 KiB of unread request bytes for at most 1s so the client reads the `403` cleanly instead of an immediate tcp reset, and close the connection.

draining is best effort: a client still sending past the 64 KiB / 1s bound may read a tcp reset instead of the `403`. the bound keeps a refusal from holding a connection open for an unwanted body. pipelined requests behind a refusal are dropped with the closed connection.

## limits

- the reason phrase is always `Blocked by network policy, do not retry`, even when a custom `deny-message` is set.
- refused `CONNECT`s are never tls-terminated just to deliver a body: clients without the run CA would see a certificate error rather than a policy refusal.
