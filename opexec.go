package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/1Password/connect-sdk-go/connect"
	connectop "github.com/1Password/connect-sdk-go/onepassword"
	"github.com/1password/onepassword-sdk-go"
)

type Request struct {
	ProtocolVersion int      `json:"protocolVersion"`
	Provider        string   `json:"provider"`
	IDs             []string `json:"ids"`
}

type Response struct {
	ProtocolVersion int               `json:"protocolVersion"`
	Values          map[string]string `json:"values"`
	// Errors carries per-id outcomes per the SecretRef exec contract. Only
	// Code is sent: per-id message text is accepted by the Gateway but
	// hidden, and putting resolver detail on the wire risks leaking secret
	// material, so full detail stays in the opexec.log trail.
	Errors map[string]ResponseError `json:"errors,omitempty"`
}

// ResponseError is the per-id error entry of the exec response.
type ResponseError struct {
	Code string `json:"code"`
}

// Wire codes for ResponseError.Code. NOT_FOUND and AMBIGUOUS_DUPLICATE_KEY
// are the two codes OpenClaw renders to the operator (with provider and id);
// the others are contract-accepted but hidden, which keeps them honest
// carriers for failures OpenClaw has no presentation for.
const (
	errCodeNotFound         = "NOT_FOUND"
	errCodeAmbiguous        = "AMBIGUOUS_DUPLICATE_KEY"
	errCodeInvalidReference = "INVALID_REFERENCE"
	errCodeProviderError    = "PROVIDER_ERROR"
)

// backendOutcome is the per-id result of one pass against one backend.
// Values/Errors hold per-reference outcomes (the E1 model: a bad id never
// poisons the batch). A failure of the backend itself (unreachable server, bad
// credentials, a blown deadline) is returned separately as the function's error
// and aborts the run (exit 1, no JSON) instead of becoming N copies of
// PROVIDER_ERROR.
type backendOutcome struct {
	Values   map[string]string
	Errors   map[string]error
	servedBy map[string]string // ref -> "connect" | "service-account"
}

func newBackendOutcome() backendOutcome {
	return backendOutcome{
		Values:   make(map[string]string),
		Errors:   make(map[string]error),
		servedBy: make(map[string]string),
	}
}

// recordValue/recordError attribute an id to the backend that produced it.
func (o *backendOutcome) recordValue(ref, value, backend string) {
	o.Values[ref] = value
	o.servedBy[ref] = backend
}

func (o *backendOutcome) recordError(ref string, err error, backend string) {
	o.Errors[ref] = err
	o.servedBy[ref] = backend
}

// idsNeedingFallback selects the per-id failures that E1's per-id fallback
// retries against the Service Account, using the exact M1/M2 policy via
// shouldFallbackToServiceAccount: not-found/field-matcher classes and 404s
// retry (the Connect token may lack vault scope or lag behind cloud); invalid
// references, vault/item ambiguity, and 400-level responses never do. Iteration
// follows orderedRefs so the retry order (and the log) is deterministic even
// though Errors is a map.
func (o backendOutcome) idsNeedingFallback(orderedRefs []string) []string {
	var retry []string
	for _, ref := range orderedRefs {
		if err, ok := o.Errors[ref]; ok && shouldFallbackToServiceAccount(err) {
			retry = append(retry, ref)
		}
	}
	return retry
}

// outcomeSummary is the mixed/partial-batch provenance line. Pure
// single-backend runs keep the exact "Served by:" lines instead. Error ids
// are counted separately from served ids: an id that Connect failed on and
// the Service Account also failed on is an error, not a service-account
// success.
func (o backendOutcome) outcomeSummary() string {
	return fmt.Sprintf("Resolution summary: connect=%d, service-account=%d, errors=%d of %d ids",
		o.valueCount("connect"), o.valueCount("service-account"), len(o.Errors), len(o.Values)+len(o.Errors))
}

func (o backendOutcome) valueCount(backend string) int {
	n := 0
	for ref := range o.Values {
		if o.servedBy[ref] == backend {
			n++
		}
	}
	return n
}

// logProvenance records which backend served the batch. Only an all-served
// run from one backend earns its exact "Served by:" line (the e2e suite and
// operators rely on those strings); anything partial or errored gets the
// honest summary instead.
func logProvenance(o backendOutcome) {
	if len(o.Errors) == 0 && len(o.Values) > 0 {
		if n := o.valueCount("connect"); n == len(o.Values) {
			log.Printf("Served by: connect")
			return
		}
		if n := o.valueCount("service-account"); n == len(o.Values) {
			log.Printf("Served by: service-account")
			return
		}
	}
	log.Println(o.outcomeSummary())
}

// classifySAError maps the 1Password SDK's untyped Resolve failure text to a
// wire code. The Service Account core exposes no typed errors, so these
// substrings are pinned from live observations (2026-12-30) of the official
// resolver: missing item -> "no item matched the secret reference query",
// missing field -> "the specified field cannot be found within the item",
// ambiguity -> "more than one field matched the secret reference". Anything
// unrecognized lands on PROVIDER_ERROR (accepted but hidden by OpenClaw) and
// the e2e per-id code assertions catch drift loudly.
func classifySAError(err error) string {
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "more than one") && strings.Contains(text, "matched"):
		return errCodeAmbiguous
	case strings.Contains(text, "no item matched"),
		strings.Contains(text, "cannot be found"):
		return errCodeNotFound
	}
	return ""
}

// errorCodeFor maps any collected failure to its wire code. Connect-side
// failures classify by their sentinel wrappers; a structured Connect API
// error without a sentinel is a reference-level HTTP answer (404 is a
// genuine not-found, other 4xx are malformed/unusable references); SA-side
// failures go through the text classifier. Anything else is an opaque
// provider failure.
func errorCodeFor(err error) string {
	switch {
	case errors.Is(err, errReferenceInvalid):
		return errCodeInvalidReference
	case errors.Is(err, errFieldNotFound), errors.Is(err, errVaultNotFound), errors.Is(err, errItemNotFound):
		return errCodeNotFound
	case errors.Is(err, errFieldAmbiguous), errors.Is(err, errVaultAmbiguous), errors.Is(err, errItemAmbiguous):
		return errCodeAmbiguous
	}
	var connErr *connectop.Error
	if errors.As(err, &connErr) {
		if connErr.StatusCode == http.StatusNotFound {
			return errCodeNotFound
		}
		return errCodeInvalidReference
	}
	if code := classifySAError(err); code != "" {
		return code
	}
	return errCodeProviderError
}

// isConnectInfraFailure reports whether a Connect-side failure says the
// backend itself is unusable (unreachable server, bad Connect credentials,
// 5xx, blown deadline) rather than something being wrong with one reference.
// Infra failures abort the whole Connect pass and take the batch fallback
// path; reference-shaped failures (our sentinels, per-ref 404/400) are
// collected per-id so one bad id cannot poison the batch.
func isConnectInfraFailure(err error) bool {
	if errors.Is(err, errReferenceInvalid) ||
		errors.Is(err, errFieldNotFound) || errors.Is(err, errFieldAmbiguous) ||
		errors.Is(err, errVaultNotFound) || errors.Is(err, errVaultAmbiguous) ||
		errors.Is(err, errItemNotFound) || errors.Is(err, errItemAmbiguous) {
		return false
	}
	var connErr *connectop.Error
	if errors.As(err, &connErr) {
		switch {
		case connErr.StatusCode == http.StatusUnauthorized,
			connErr.StatusCode == http.StatusForbidden,
			connErr.StatusCode >= http.StatusInternalServerError:
			return true
		default:
			return false
		}
	}
	// Deadline/cancel/transport/etc.: the backend itself is suspect.
	return true
}

// Sentinels for failures raised by our own Connect code path, so main() can
// classify whether a Connect failure is worth retrying against the Service
// Account. errReferenceInvalid is a syntax problem both backends see identically
// (so it must not fall back); errVaultAmbiguous / errItemAmbiguous mean the
// vault data itself is ambiguous and must surface, because the Service Account
// resolver faces the same duplicates and could silently pick a winner.
// errFieldNotFound / errFieldAmbiguous and errVaultNotFound / errItemNotFound
// come from our own resolution/matching, which differs from 1Password's
// official Resolve used on the Service Account side (so they may be rescued there).
var (
	errReferenceInvalid = errors.New("invalid 1Password reference")
	errFieldNotFound    = errors.New("field not found on item")
	errFieldAmbiguous   = errors.New("ambiguous field match")
	errVaultNotFound    = errors.New("no vault matched title")
	errVaultAmbiguous   = errors.New("multiple vaults matched title")
	errItemNotFound     = errors.New("no item matched title")
	errItemAmbiguous    = errors.New("multiple items matched title")
)

// callWithDeadline runs fn and returns either its result or ctx.Err(),
// whichever happens first. The Connect SDK exposes no context-aware methods and
// builds requests with http.DefaultClient (no timeout), so this call-site guard
// is the only way to guarantee opexec never blocks past the deadline. fn may keep
// running after we return; acceptable because opexec is a one-shot CLI that exits
// immediately after, and the OS reclaims the goroutine.
func callWithDeadline[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type res struct {
		v   T
		err error
	}
	ch := make(chan res, 1)
	go func() { v, err := fn(); ch <- res{v, err} }()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// GetSecretFromOP resolves refs through the Service Account path. Per-ref
// Resolve failures are collected per-id (E1): the batch continues and each
// failed id gets a classified wire code. Only failures of the backend itself
// (client/credential setup, a blown deadline) come back as a batch error.
func GetSecretFromOP(ctx context.Context, refs []string) (backendOutcome, error) {
	out := newBackendOutcome()
	client, err := onepassword.NewClient(
		ctx,
		onepassword.WithServiceAccountToken(os.Getenv("OP_SERVICE_ACCOUNT_TOKEN")),
		onepassword.WithIntegrationInfo("opexec for OpenClaw", "v1.0.0"),
	)
	if err != nil {
		return backendOutcome{}, fmt.Errorf("1Password unable to connect due to: %w", err)
	}

	log.Println("1Password connected.")

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return backendOutcome{}, fmt.Errorf("1Password retrieval cancelled before %s: %w", ref, err)
		}
		val, err := client.Secrets().Resolve(ctx, ref)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return backendOutcome{}, fmt.Errorf("1Password retrieval cancelled during %s: %w", ref, err)
			}
			out.recordError(ref, fmt.Errorf("1Password unable to retrieve the secret for %s due to: %w", ref, err), "service-account")
			continue
		}
		out.recordValue(ref, val, "service-account")
	}

	return out, nil
}

// secretReference is a parsed op:// reference. Section is empty for the
// 3-part op://vault/item/field form.
type secretReference struct {
	vault   string
	item    string
	section string
	field   string
}

// implicitSectionID is the section ID that 1Password Connect assigns to
// fields that are not inside an explicit section. A field carrying it must
// be treated as unsectioned when matching a 3-part reference.
const implicitSectionID = "add more"

// parseReference splits an op:// reference into its parts, accepting the
// 3-part op://vault/item/field and 4-part op://vault/item/section/field
// forms. Anything else wraps errReferenceInvalid.
func parseReference(ref string) (secretReference, error) {
	invalid := fmt.Errorf("OP Connect cannot continue, %s is not a valid 1Password reference string: %w", ref, errReferenceInvalid)
	if !strings.HasPrefix(ref, "op://") {
		return secretReference{}, invalid
	}
	parts := strings.Split(strings.TrimPrefix(ref, "op://"), "/")
	if len(parts) != 3 && len(parts) != 4 {
		return secretReference{}, invalid
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return secretReference{}, invalid
		}
	}
	if len(parts) == 3 {
		return secretReference{vault: parts[0], item: parts[1], field: parts[2]}, nil
	}
	return secretReference{vault: parts[0], item: parts[1], section: parts[2], field: parts[3]}, nil
}

// findMatchingField returns the single field on item selected by the
// section/field parts of ref. Both section and field match on either their
// label or their server-assigned ID. Fields Connect marks with
// implicitSectionID count as unsectioned. It returns errFieldNotFound when
// nothing matches and errFieldAmbiguous when more than one field does.
func findMatchingField(item *connectop.Item, ref secretReference) (*connectop.ItemField, error) {
	var matches []*connectop.ItemField
	for _, field := range item.Fields {
		if field.Label != ref.field && field.ID != ref.field {
			continue
		}
		if ref.section == "" {
			// Unsectioned reference: Connect represents a sectionless field
			// either with a nil Section or the implicit "add more" section.
			if field.Section != nil && field.Section.ID != implicitSectionID {
				continue
			}
		} else {
			if field.Section == nil {
				continue
			}
			if field.Section.Label != ref.section && field.Section.ID != ref.section {
				continue
			}
		}
		matches = append(matches, field)
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, errFieldNotFound
	default:
		return nil, errFieldAmbiguous
	}
}

// connectIDPattern matches the shape of a Connect vault/item ID: 26 lowercase
// alphanumeric characters. It mirrors the SDK's internal isValidUUID so
// reference parts can be dispatched to explicit ID or title resolution.
var connectIDPattern = regexp.MustCompile(`^[a-z0-9]{26}$`)

// resolveVaultID maps a reference's vault part to a vault ID. ID-shaped parts
// are trusted as-is (matching the SDK's own behavior); titles are looked up
// and must match exactly one vault, so duplicate titles surface as
// errVaultAmbiguous instead of being hidden by the Service Account fallback.
// Resolved IDs are cached for the run.
func resolveVaultID(ctx context.Context, conn connect.Client, cache map[string]string, vaultRef string) (string, error) {
	if id, ok := cache[vaultRef]; ok {
		return id, nil
	}
	vaultID := vaultRef
	if !connectIDPattern.MatchString(vaultRef) {
		vaults, err := callWithDeadline(ctx, func() ([]connectop.Vault, error) {
			return conn.GetVaultsByTitle(vaultRef)
		})
		if err != nil {
			return "", fmt.Errorf("vault lookup for %q failed: %w", vaultRef, err)
		}
		switch len(vaults) {
		case 0:
			return "", fmt.Errorf("no vault titled %q: %w", vaultRef, errVaultNotFound)
		case 1:
			vaultID = vaults[0].ID
		default:
			return "", fmt.Errorf("%d vaults titled %q: %w", len(vaults), vaultRef, errVaultAmbiguous)
		}
	}
	cache[vaultRef] = vaultID
	return vaultID, nil
}

// resolveItem fetches the item named by a reference's item part from vaultID.
// ID-shaped parts are fetched directly; titles are searched and must match
// exactly one item, so duplicate titles surface as errItemAmbiguous instead
// of silently resolving to whichever entry a title guess would return.
func resolveItem(ctx context.Context, conn connect.Client, itemRef, vaultID string) (*connectop.Item, error) {
	if connectIDPattern.MatchString(itemRef) {
		return callWithDeadline(ctx, func() (*connectop.Item, error) {
			return conn.GetItemByUUID(itemRef, vaultID)
		})
	}
	items, err := callWithDeadline(ctx, func() ([]connectop.Item, error) {
		return conn.GetItemsByTitle(itemRef, vaultID)
	})
	if err != nil {
		return nil, err
	}
	switch len(items) {
	case 0:
		return nil, fmt.Errorf("no item titled %q in vault %q: %w", itemRef, vaultID, errItemNotFound)
	case 1:
		return &items[0], nil
	default:
		return nil, fmt.Errorf("%d items titled %q in vault %q: %w", len(items), itemRef, vaultID, errItemAmbiguous)
	}
}

// GetSecretFromConnect resolves refs through the Connect path. Reference-
// shaped failures (bad syntax, our resolution sentinels, per-ref 4xx) are
// collected per-id (E1) so one bad id cannot poison the batch; a failure
// that says the Connect backend itself is unusable (isConnectInfraFailure)
// aborts the pass and returns a batch error, which keeps the dead-server
// fallback a whole-batch path with its familiar "Served by:" provenance.
func GetSecretFromConnect(ctx context.Context, refs []string) (backendOutcome, error) {
	out := newBackendOutcome()

	conn, err := connect.NewClientFromEnvironment()
	if err != nil {
		return backendOutcome{}, fmt.Errorf("OP Connect could not connect to the server because of: %w", err)
	}

	log.Println("OP Connect client initialized.")

	itemCache := make(map[string]*connectop.Item)
	vaultCache := make(map[string]string)

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return backendOutcome{}, fmt.Errorf("OP Connect cancelled before %s: %w", ref, err)
		}
		parsed, perr := parseReference(ref)
		if perr != nil {
			out.recordError(ref, perr, "connect")
			continue
		}

		// Resolve vault and item explicitly (instead of conn.GetItem's opaque
		// title-or-UUID guesswork) so duplicate titles are detected as
		// ambiguity and surfaced rather than masked by the fallback.
		vaultID, verr := resolveVaultID(ctx, conn, vaultCache, parsed.vault)
		if verr != nil {
			wrapped := fmt.Errorf("OP Connect could not resolve the vault for %s because of: %w", ref, verr)
			if isConnectInfraFailure(verr) {
				return backendOutcome{}, wrapped
			}
			out.recordError(ref, wrapped, "connect")
			continue
		}

		cacheKey := vaultID + "/" + parsed.item

		item, exists := itemCache[cacheKey]
		if !exists {
			// The resolvers below bound the SDK's blocking calls with ctx via
			// callWithDeadline so a hung Connect server can't block past the
			// deadline.
			var ferr error
			item, ferr = resolveItem(ctx, conn, parsed.item, vaultID)
			if ferr != nil {
				wrapped := fmt.Errorf("OP Connect could not retrieve the item for %s because of: %w", ref, ferr)
				if isConnectInfraFailure(ferr) {
					return backendOutcome{}, wrapped
				}
				out.recordError(ref, wrapped, "connect")
				continue
			}
			// Store the retrieved item in the cache for subsequent loops
			itemCache[cacheKey] = item
		}

		field, ferr := findMatchingField(item, parsed)
		if ferr != nil {
			if errors.Is(ferr, errFieldNotFound) {
				out.recordError(ref, fmt.Errorf("OP Connect could not find the requested field on the item for %s: %w", ref, ferr), "connect")
			} else {
				out.recordError(ref, fmt.Errorf("OP Connect more than one field matched %s: %w", ref, ferr), "connect")
			}
			continue
		}

		out.recordValue(ref, field.Value, "connect")
	}

	return out, nil

}

// shouldFallbackToServiceAccount decides whether a GetSecretFromConnect failure
// warrants retrying every reference against the Service Account path. It falls
// back only when the Connect side itself is suspect (unreachable/unhealthy, bad
// Connect credentials, a timeout, or a case where 1Password's official resolver
// may succeed where our hand-rolled field matcher did not). Unambiguous
// reference/config errors are surfaced immediately so they are not masked.
func shouldFallbackToServiceAccount(err error) bool {
	if err == nil {
		return false
	}
	// A malformed reference fails identically on both backends; nothing to recover.
	if errors.Is(err, errReferenceInvalid) {
		return false
	}
	// Duplicate vault/item titles are a data problem in the vault itself; the
	// Service Account resolver sees the same duplicates and could silently
	// pick a winner, so ambiguity surfaces instead of gambling on the fallback.
	if errors.Is(err, errVaultAmbiguous) || errors.Is(err, errItemAmbiguous) {
		return false
	}
	// Our matcher's title/field resolution differs from the official Resolve,
	// so give the Service Account path a chance to succeed.
	if errors.Is(err, errFieldNotFound) || errors.Is(err, errFieldAmbiguous) ||
		errors.Is(err, errVaultNotFound) || errors.Is(err, errItemNotFound) {
		return true
	}
	// Structured Connect API errors are distinguishable by HTTP status.
	var connErr *connectop.Error
	if errors.As(err, &connErr) {
		switch {
		case connErr.StatusCode == http.StatusUnauthorized,
			connErr.StatusCode == http.StatusForbidden,
			connErr.StatusCode == http.StatusNotFound:
			// Bad Connect credentials/scope, missing vault scope, or stale cache;
			// the Service Account uses different credentials and may see the item.
			return true
		case connErr.StatusCode >= http.StatusInternalServerError:
			// Server-side problem on the Connect side.
			return true
		default:
			// 400, etc. -> malformed/unusable request; surface it.
			return false
		}
	}
	// The Connect attempt hit its deadline / was cancelled.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	// Default: assume transport/connectivity and let the Service Account try.
	return true
}

// decodeRequest strictly parses the OpenClaw exec request envelope. Unknown
// fields are rejected rather than silently ignored: answering a request that
// carries directives this build does not understand risks serving values
// while quietly not honoring behavior the caller asked for. Protocol
// additions are supposed to bump protocolVersion, which validateRequest
// already polices, so strictness here is the belt to that suspenders.
// Trailing data after the JSON object is rejected too, matching
// json.Unmarshal's strictness. Caveat inherited from encoding/json: field
// matching is case-insensitive, so {"IDS": [...]} still binds to IDs; this
// catches foreign field NAMES, not unusual casing.
func decodeRequest(raw []byte) (Request, error) {
	var req Request
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Request{}, err
	}
	if dec.More() {
		return Request{}, errors.New("unexpected trailing data after the request JSON object")
	}
	return req, nil
}

// supportedProtocolVersion is the version of OpenClaw's SecretRef exec
// protocol (the stdin/stdout envelope defined by the Gateway, not opexec's
// own version) that this build implements.
// https://docs.openclaw.ai/gateway/secrets/secretref-contract
const supportedProtocolVersion = 1

// validateRequest rejects requests whose envelope this build cannot honor.
// protocolVersion is OpenClaw's exec protocol version sent by the Gateway:
// answering a request in a protocol we do not implement would be silent
// contract drift, so anything other than the implemented version is refused
// before any credential check or network call. A request with no ids (or an
// empty/whitespace-only id) is likewise refused: it is a caller bug, and a
// successful-looking empty response would hide it. The provider alias is
// deliberately NOT validated: per the contract it is the operator-chosen
// secrets.providers.<alias> name from the OpenClaw config
// (^[a-z][a-z0-9_-]{0,63}$), which need not be "opexec".
func validateRequest(req Request) error {
	if req.ProtocolVersion != supportedProtocolVersion {
		return fmt.Errorf("unsupported protocolVersion %d: this build implements OpenClaw exec protocol version %d", req.ProtocolVersion, supportedProtocolVersion)
	}
	if len(req.IDs) == 0 {
		return errors.New("request contains no ids")
	}
	for i, id := range req.IDs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("request contains an empty id at position %d", i)
		}
	}
	return nil
}

// normalizeRefs returns the request's references with surrounding whitespace
// trimmed. OpenClaw itself cannot send ids containing whitespace (exec ids
// must match ^[A-Za-z0-9][A-Za-z0-9._:/#-]{0,255}$ per the SecretRef
// contract), so this is defense-in-depth for hand-edited payloads and other
// callers, applied once so BOTH backends see identical strings. Inner
// whitespace is preserved: it is legitimate title content (e.g.
// "op://My Vault/Some Item/field"). Responses are keyed by the canonical
// Responses are keyed by the canonical (trimmed) id; the raw request is
// already logged for forensics. Duplicate ids are deduplicated in first-seen
// order to avoid redundant Resolve calls and duplicate log lines.
func normalizeRefs(req Request) []string {
	refs := make([]string, 0, len(req.IDs))
	seen := make(map[string]struct{}, len(req.IDs))
	for _, id := range req.IDs {
		ref := strings.TrimSpace(id)
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	return refs
}

func main() {
	log.SetOutput(os.Stderr)
	logToFile := flag.Bool("file", false, "write logs to opexec.log in addition to stderr")
	timeout := flag.Duration("timeout", 9*time.Second, "overall deadline for secret retrieval; keep below OpenClaw timeoutMs")
	flag.Parse()

	parentCtx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if *logToFile {
		f, err := os.OpenFile("opexec.log", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0600)
		if err != nil {
			log.Fatalf("error opening log file: %v", err)
		}
		defer f.Close()
		multiWriter := io.MultiWriter(os.Stderr, f)
		log.SetOutput(multiWriter)
	}

	log.Println("Log setup, starting to read standard input")

	rawInput, err := io.ReadAll(os.Stdin)
	if err != nil {
		log.Fatalf("Failed to read standard input: %v", err)
	}

	log.Printf("Raw input received: %s", string(rawInput))

	req, err := decodeRequest(rawInput)
	if err != nil {
		log.Fatalf("Unable to parse raw input as JSON: %v", err)
	}
	// Reject an envelope we cannot honor before touching credentials or the network.
	if verr := validateRequest(req); verr != nil {
		log.Fatalf("Rejecting request: %v", verr)
	}
	refs := normalizeRefs(req)

	log.Printf("Found out the list of References is : %s", refs)

	haveConnect := os.Getenv("OP_CONNECT_HOST") != "" && os.Getenv("OP_CONNECT_TOKEN") != ""
	haveSA := os.Getenv("OP_SERVICE_ACCOUNT_TOKEN") != ""

	if !haveConnect && !haveSA {
		log.Fatalln("Environment Variable(s) not found! To use Connect, set OP_CONNECT_HOST and OP_CONNECT_TOKEN. To use 1Password, set OP_SERVICE_ACCOUNT_TOKEN.")
	}

	// E1 orchestration. Per-id failures never abort the run: they are logged
	// with full detail, retried against the Service Account when the M1/M2
	// policy allows (failed ids only), and reported in the response's
	// errors object with a contract wire code. Only backend-level failures
	// (dead server, bad credentials, blown deadline) keep the process-level
	// path: exit 1, no JSON.
	out := newBackendOutcome()
	if haveConnect {
		// Connect is primary; when a Service Account fallback is available, cap
		// Connect below the overall deadline so a slow-but-alive Connect server
		// can't starve the fallback. Without a fallback, Connect gets the full budget.
		connectCtx := parentCtx
		cancelC := func() {}
		if haveSA {
			connectCtx, cancelC = context.WithTimeout(parentCtx, *timeout*3/5)
		}
		connectOut, cerr := GetSecretFromConnect(connectCtx, refs)
		cancelC()

		if cerr != nil {
			// Backend-level Connect failure: the whole-batch fallback path,
			// byte-identical to pre-E1 so dead-Connect runs behave exactly
			// as before.
			if haveSA && shouldFallbackToServiceAccount(cerr) && parentCtx.Err() == nil {
				log.Printf("Connect failed (%v); falling back to Service Account for all %d refs", cerr, len(refs))
				saOut, saErr := GetSecretFromOP(parentCtx, refs)
				if saErr != nil {
					log.Fatalf("Error retrieving secret: %s", saErr)
				}
				out = saOut
				log.Printf("Served by: service-account (Connect had failed)")
				logIDErrors(refs, out, "Service Account")
				if len(out.Errors) > 0 {
					log.Println(out.outcomeSummary())
				}
			} else {
				log.Fatalf("Error retrieving secret: %s", cerr)
			}
		} else {
			out = connectOut
			logIDErrors(refs, out, "Connect")

			if retry := out.idsNeedingFallback(refs); haveSA && len(retry) > 0 && parentCtx.Err() == nil {
				// E1 per-id fallback: retry exactly the failed ids, never
				// re-fetching what Connect already resolved.
				log.Printf("Connect left %d of %d id(s) unresolved; falling back to Service Account for those", len(retry), len(refs))
				saOut, saErr := GetSecretFromOP(parentCtx, retry)
				if merr := mergeSAFallback(&out, retry, saOut, saErr); merr != nil {
					log.Fatalf("Error retrieving secret: %s", merr)
				}
				logIDErrors(retry, out, "Service Account")
			}
			logProvenance(out)
		}
	} else {
		saOut, saErr := GetSecretFromOP(parentCtx, refs)
		if saErr != nil {
			log.Fatalf("Error retrieving secret: %s", saErr)
		}
		out = saOut
		logIDErrors(refs, out, "Service Account")
		logProvenance(out)
	}

	log.Println("Got the secret values.")

	resp := Response{
		ProtocolVersion: req.ProtocolVersion,
		Values:          out.Values,
	}
	if len(out.Errors) > 0 {
		resp.Errors = make(map[string]ResponseError, len(out.Errors))
		for ref, idErr := range out.Errors {
			resp.Errors[ref] = ResponseError{Code: errorCodeFor(idErr)}
		}
	}

	respData, err := json.Marshal(resp)
	if err != nil {
		log.Fatalf("Failed to generate JSON for output: %v", err)
	}
	log.Println("Outputting the response.")

	fmt.Println(string(respData))
}

// mergeSAFallback applies the Service Account fallback result for retry onto
// Connect's outcome. If the Service Account backend itself failed (saErr != nil)
// but Connect already resolved at least one secret, those healthy secrets are
// preserved and the retried ids carry saErr as per-id failures instead of
// aborting the whole batch.
func mergeSAFallback(out *backendOutcome, retry []string, saOut backendOutcome, saErr error) error {
	if saErr != nil {
		if len(out.Values) == 0 {
			return saErr
		}
		log.Printf("Service Account fallback failed (%v); preserving %d secret(s) already resolved by Connect", saErr, len(out.Values))
		for _, ref := range retry {
			out.recordError(ref, saErr, "service-account")
		}
		return nil
	}
	// The Service Account attempt is the last word on retried ids.
	for _, ref := range retry {
		delete(out.Errors, ref)
	}
	for ref, val := range saOut.Values {
		out.recordValue(ref, val, "service-account")
	}
	for ref, idErr := range saOut.Errors {
		out.recordError(ref, idErr, "service-account")
	}
	return nil
}

// logIDErrors logs every collected per-id failure for the given ids, in
// request order, with the full underlying error text (wire responses carry
// only the code; the log carries the diagnosis).
func logIDErrors(refs []string, out backendOutcome, backend string) {
	for _, ref := range refs {
		if idErr, ok := out.Errors[ref]; ok {
			log.Printf("%s could not resolve %s (code %s): %v", backend, ref, errorCodeFor(idErr), idErr)
		}
	}
}
