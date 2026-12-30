# costnative-go

Go client for the [Costnative](https://costnative.com) Public API: a typed method for every
operation, iteration over every page, safe retries and exact decimal money, with no dependency beyond
the standard library.

Guide: <https://docs.costnative.com/developers/sdks>.

## Install

```bash
go get github.com/costnative/costnative-go
```

It needs Go 1.24 or later and an API token, created under **Settings**, **API tokens**, in any
Costnative organization.

## Quick start

```go
package main

import (
	"context"
	"log"
	"os"

	costnative "github.com/costnative/costnative-go"
)

func main() {
	client, err := costnative.New(os.Getenv("COSTNATIVE_API_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}

	for workspace, err := range client.AllWorkspaces(context.Background(), costnative.ListWorkspacesParams{}) {
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("%s: %s", workspace.ID, workspace.Name)
	}
}
```

## Names

A name comes from the operation's address in the [API reference](https://docs.costnative.com/api), so one you
know gives you the others. `GET /v1/costs/summary`, the operation `GetCostSummary`, is:

- Go: `client.GetCostSummary`, the operation itself
- Python, TypeScript: `client.costs.get_summary`, `client.costs.getSummary`, the address's first word, then the rest
- MCP tool: `get_cost_summary`, the operation in snake case
- Command: `costnative cost get-summary`, the Python name in the singular, with hyphens
- Terraform: `costnative_cost_summary`, the operation without its verb

`GET /v1/costs`, the cost by service, region or tag, is `QueryCosts`: `costs.query`, `query_costs`, `cost query`,
`costnative_costs`.

A list also comes as `All...`, which reads every page: `AllBudgets` those of `ListBudgets`, `AllCosts` those of
`QueryCosts`.

## Configuration

```go
client, err := costnative.New(os.Getenv("COSTNATIVE_API_TOKEN"),
	costnative.WithWorkspaceID("wsp_aaaa"),          // the workspace of a call that names none
	costnative.WithTimeout(60*time.Second),          // for each attempt, 30 seconds by default, 0 for no limit
	costnative.WithMaxRetries(5),                    // after a server error, 3 by default, 0 for none
	costnative.WithMaxRateLimitWait(10*time.Second), // for all rate limits of a call, 60 seconds by default
	costnative.WithUserAgent("my-app/1.4.0"),        // names your program to the API
)
```

Building an AI agent? Set `WithAgent`, so that an Owner's setting for AI agents applies to it. `client.WithAgent`
does the same for a client you already have.

`WithBaseURL` points the client at another host, and `WithHTTPClient` bases it on an HTTP client of yours.
The client follows no redirect, because the token would travel along: the call fails, and the error names the
host to set as the base URL.

A create that gets no answer in time is sent once more under its `Idempotency-Key`, so it never creates twice. Any
other call fails. `costnative.Timeout(2*time.Minute)`, passed to a call, sets the limit for that call alone.

White space around the token is dropped. `New` refuses a token that is empty or holds a character no token has.

The token is an organization token (`cf_org_`) or a workspace token (`cf_ws_`). A workspace token works
in its own workspace only: lists return that workspace's items, naming another workspace returns a 404
error, as an absent one does, and organization-level calls such as billing need an organization token.

## Calling the API

Each operation is one method. The ids in its path are arguments, its query is a struct named after it,
and its body is one struct:

```go
budgets, err := client.ListBudgets(ctx, costnative.ListBudgetsParams{WorkspaceID: "wsp_aaaa", Limit: 50})

budget, err := client.GetBudget(ctx, "bud_bbbb")
```

A query field left at its zero value is not sent. A field that means something at zero or `false` is a
pointer, which `Ptr` makes: `costnative.Ptr(false)`.

`WorkspaceID` left empty is the one `WithWorkspaceID` set. A call that needs a workspace and has neither fails
before it is sent. `QueryCosts`, `GetCostSummary`, `ListBudgets`, `ListAnomalies` and `ListEvents` need none and read
every workspace the token reaches. `client.GetMe` answers the token's own as `DefaultWorkspaceID`, and
`client.WithWorkspaceID("wsp_cccc")` is a copy of the client for another one.

### Change part of an object

An update sends only the fields you set. A field that can be emptied is a `Nullable`, which says which
of three things you mean:

```go
folder, err := client.UpdateFolder(ctx, "fld_bbbb", costnative.UpdateFolderRequest{
	ParentFolderID: costnative.Value("fld_aaaa"), // set it
	SavedFilterID:  costnative.Null[string](),    // empty it
	// Name is left out, so it keeps its value
})
```

### Change an object only if nobody else did

An object you read, create or update carries its version in `ETag`. Pass it to a write, and the write
applies only while the object is unchanged:

```go
budget, err := client.GetBudget(ctx, "bud_bbbb")
if err != nil {
	log.Fatal(err)
}
err = client.DeleteBudget(ctx, budget.ID, costnative.IfMatch(budget.ETag))
if costnative.IsPreconditionFailed(err) {
	log.Print("someone changed it since: read it again before you retry")
}
```

An object read from a list carries no version. `IfMatch` with its empty `ETag` fails before the write is
sent, and a write without `IfMatch` applies whatever the version. The reference says which methods take `IfMatch`. Any other refuses it before it is sent.

## Pagination

A list method such as `ListBudgets` reads one page. Its twin `AllBudgets` reads every page and yields the
items one by one, until there are no more or your loop stops:

```go
for budget, err := range client.AllBudgets(ctx, costnative.ListBudgetsParams{}) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(budget.Name)
}
```

It asks for the largest pages the API serves unless `Limit` says otherwise. To page yourself, read
`Data` and ask for the next `Page` while `HasNextPage()` of its `Links` is true.

## Errors

A call the API refuses fails with a `*costnative.CostnativeError`: its `Status`, the machine-readable
`Code`, the `Detail`, the parts of the request it refused in `FieldErrors`, and the `TraceID` and
`RequestID` to quote to support.

```go
budget, err := client.GetBudget(ctx, "bud_bbbb")
var refused *costnative.CostnativeError
switch {
case costnative.IsNotFound(err):
	log.Print("the token sees no such budget")
case errors.As(err, &refused) && refused.IsRetryable:
	log.Print("the same request can succeed later")
case err != nil:
	log.Fatal(err)
}
```

`Error` is one line with the status, the code, what went wrong and the `RequestID`:
`costnative: 404 not_found: No such budget. (request req_42)`. An answer the client cannot read, such as a page
a proxy answers in place of the API, is a `CostnativeError` too.

- `IsNotFound(err)`: the object does not exist or is not visible to the token. A proxy's 404 is not a
  missing object, and an ID of another form than the object's is a 400.
- `IsUnauthorized(err)`: the API does not accept the token.
- `IsForbidden(err)`: the API refuses the token this request.
- `IsConflict(err)`: the request conflicts with the state of the object.
- `IsPreconditionFailed(err)`: an `IfMatch` that is no longer current.
- `IsIdempotencyKeyReused(err)`: an `IdempotencyKey` already used with another request.
- `IsRateLimited(err)`: the token is out of requests, and `RetryAfter` says for how long.
- `IsPlanUpgradeRequired(err)`: the organization's plan does not include it.
- `IsMissingCapability(err)`: the token lacks a capability, which `MissingCapability(err)` names.
- `IsAgentWritesDisabled(err)`: the organization does not let AI agents create and change objects.
- `HasCode(err, code)`: one of the `FieldErrors` carries `code`.

## Retries

A 429 is retried for every method, because the API's rate limiter refuses a request before it runs. The
wait honours `Retry-After` and stops when the context is done. The waits of one call stay within 60
seconds in all, or what `WithMaxRateLimitWait` sets, and a longer one returns the error at once.

A server error or a lost connection is retried up to three times for a read, an update, a deletion and
every create, but not for an action such as a sync, which could run twice. After a server error a write
with `IfMatch` is not sent again either, because the first attempt may have changed the version. A
proxy's 404 while the API restarts is retried like a server error. A create that
gets no answer in time is sent once more, and no other request that times out is.

A deletion can be answered as not found when its first attempt removed the object and only the answer
was lost. After a deletion, `IsNotFound(err)` means the object is gone, or that the id is wrong or out
of the token's reach. Treat it as done only when the id came from this token's own read.

Every create sends its own `Idempotency-Key` and repeats it on each retry, so the API answers a retried
create with its first response instead of creating twice. Pass `IdempotencyKey` to choose the key, for
example so that a job run again gets what its first run created. A replayed answer leaves out what the
API shows only once, such as a webhook's generated signing secret. `ResponseInto` tells the two apart:

```go
var info costnative.ResponseInfo
folder, err := client.CreateFolder(ctx, costnative.CreateFolderRequest{Name: "Finance"},
	costnative.IdempotencyKey("finance-folder-setup"), costnative.ResponseInto(&info))
if err == nil && info.IsReplayed {
	log.Printf("an earlier attempt created %s", folder.ID)
}
```

## Money

An amount is a `costnative.Decimal`, the exact decimal string the API writes (`"1250.50000000"`), never a
`float64`. Compare amounts with `Equal` or `Cmp`, which ignore the scale, and take the exact value with
`Rat`. `ParseDecimal` checks an amount before it is sent. Percentages are `float64`.

## Upload cost files

```go
costs, err := os.Open("costs-2026-10.csv")
if err != nil {
	log.Fatal(err)
}
defer costs.Close()

upload, err := client.UploadCustomCosts(ctx, "prv_aaaa", []costnative.UploadFile{{Name: "costs-2026-10.csv", Content: costs}})
```

The API reads each file's name and checks its ending, `.csv` or `.csv.gz` for cost files.

## Verify a webhook

`VerifyWebhook` checks that a delivery to a webhook channel came from Costnative and returns its
body. Pass the body exactly as received, before any JSON parsing, the request's headers and the channel's signing secret as
Costnative showed it, `whsec_` followed by base64. It checks every signature in
`webhook-signature`, so a delivery signed during a secret rotation verifies with either secret, and
refuses a `webhook-timestamp` more than five minutes from now. The code `invalid_secret` means that the
secret you passed is not a webhook secret, whatever the delivery.

```go
package main

import (
    "errors"
    "io"
    "log"
    "net/http"
    "os"

    costnative "github.com/costnative/costnative-go"
)

func main() {
    secret := os.Getenv("COSTNATIVE_WEBHOOK_SECRET")
    http.HandleFunc("/costnative", func(w http.ResponseWriter, r *http.Request) {
        body, err := io.ReadAll(r.Body)
        if err != nil {
            http.Error(w, "unreadable", http.StatusBadRequest)
            return
        }
        event, err := costnative.VerifyWebhook(body, r.Header, secret)
        var refused *costnative.WebhookVerificationError
        if errors.As(err, &refused) && refused.Code == costnative.WebhookErrorInvalidSecret {
            log.Print(err)
            http.Error(w, "misconfigured", http.StatusInternalServerError)
            return
        }
        if err != nil {
            http.Error(w, "unverified", http.StatusUnauthorized)
            return
        }
        log.Printf("%s: %s", event.Type, event.Subject)
    })
    log.Fatal(http.ListenAndServe(":8080", nil))
}
```

## Reference

Every method, type and field is documented on
[pkg.go.dev](https://pkg.go.dev/github.com/costnative/costnative-go). Methods and types are
generated from the Public API's contract, and `contract_test.go` checks each of them against it.

A value the API may add to, such as a provider, is a type that says so. Expect one you do not know.

## Versions

Versions are `v0.1.N`, and each release raises the last number. Where a release asks you to change something,
that line of its [release notes](https://github.com/costnative/costnative-go/releases) starts with `Breaking:`.

The Costnative Go, Python and TypeScript clients share one version number, and any release may add what a
newer API contract adds. The package's `ContractSHA256` names that contract: it is the SHA-256 of
the API document the client was generated from, the copy in `testdata/public.v1.json`.

## Development

```bash
# Run tests, including the contract test against testdata/public.v1.json
make test

# Lint
make lint

# Format
make fmt
```

`contract.go` and the files that end in `.gen.go` are generated, so a change to them arrives from the
generator with the next release.

## Support

Questions, bugs, ideas and vulnerabilities all go to <https://costnative.com/contact>. Name the version you
use and the message you saw, and leave out tokens. [SECURITY.md](https://github.com/costnative/costnative-go/blob/main/SECURITY.md)
says what else a vulnerability report needs.

## Documentation for AI agents

The documentation is Markdown too. The guide to this package is
<https://docs.costnative.com/developers/sdks.md>, and <https://docs.costnative.com/llms.txt> is where an
agent starts. Every guide is Markdown at its address with `.md` at the end, and
<https://docs.costnative.com/llms-full.txt> holds them all in one file to search.
The API's contract is <https://docs.costnative.com/openapi/public.v1.json>.

## License

Apache-2.0, see `LICENSE`.
