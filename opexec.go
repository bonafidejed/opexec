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

func GetSecretFromOP(ctx context.Context, refs []string) (map[string]string, error) {
	vals := make(map[string]string)
	client, err := onepassword.NewClient(
		ctx,
		onepassword.WithServiceAccountToken(os.Getenv("OP_SERVICE_ACCOUNT_TOKEN")),
		onepassword.WithIntegrationInfo("opexec for OpenClaw", "v1.0.0"),
	)
	if err != nil {
		return vals, fmt.Errorf("1Password unable to connect due to: %w", err)
	}

	log.Println("1Password connected.")

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return vals, fmt.Errorf("1Password retrieval cancelled before %s: %w", ref, err)
		}
		val, err := client.Secrets().Resolve(ctx, ref)
		if err != nil {
			return vals, fmt.Errorf("1Password unable to retrieve the secret for %s due to: %w", ref, err)
		}
		vals[ref] = val
	}

	return vals, nil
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
	switch len(parts) {
	case 3:
		return secretReference{vault: parts[0], item: parts[1], field: parts[2]}, nil
	case 4:
		return secretReference{vault: parts[0], item: parts[1], section: parts[2], field: parts[3]}, nil
	default:
		return secretReference{}, invalid
	}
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

func GetSecretFromConnect(ctx context.Context, refs []string) (map[string]string, error) {
	vals := make(map[string]string)

	conn, err := connect.NewClientFromEnvironment()
	if err != nil {
		return vals, fmt.Errorf("OP Connect could not connect to the server because of: %w", err)
	}

	log.Println("OP Connect client initialized.")

	itemCache := make(map[string]*connectop.Item)
	vaultCache := make(map[string]string)

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return vals, fmt.Errorf("OP Connect cancelled before %s: %w", ref, err)
		}
		parsed, perr := parseReference(ref)
		if perr != nil {
			return vals, perr
		}

		// Resolve vault and item explicitly (instead of conn.GetItem's opaque
		// title-or-UUID guesswork) so duplicate titles are detected as
		// ambiguity and surfaced rather than masked by the fallback.
		vaultID, verr := resolveVaultID(ctx, conn, vaultCache, parsed.vault)
		if verr != nil {
			return vals, fmt.Errorf("OP Connect could not resolve the vault for %s because of: %w", ref, verr)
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
				return vals, fmt.Errorf("OP Connect could not retrieve the item for %s because of: %w", ref, ferr)
			}
			// Store the retrieved item in the cache for subsequent loops
			itemCache[cacheKey] = item
		}

		field, ferr := findMatchingField(item, parsed)
		if ferr != nil {
			if errors.Is(ferr, errFieldNotFound) {
				return vals, fmt.Errorf("OP Connect the [section/]field does not exist on %s: %w", ref, ferr)
			}
			return vals, fmt.Errorf("OP Connect more than one field matched %s: %w", ref, ferr)
		}

		vals[ref] = field.Value
	}

	return vals, nil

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
			connErr.StatusCode == http.StatusForbidden:
			// Bad Connect credentials/scope; the Service Account uses different creds.
			return true
		case connErr.StatusCode >= http.StatusInternalServerError:
			// Server-side problem on the Connect side.
			return true
		default:
			// 404 not-found, 400, etc. -> a reference problem; surface it.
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
// (trimmed) id; the raw request is already logged for forensics.
func normalizeRefs(req Request) []string {
	refs := make([]string, 0, len(req.IDs))
	for _, id := range req.IDs {
		refs = append(refs, strings.TrimSpace(id))
	}
	return refs
}

func main() {
	var err error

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

	log.Printf("Raw input received: %s\n", string(rawInput))

	req, err := decodeRequest(rawInput)
	if err != nil {
		log.Fatalf("Unable to parse raw input as JSON: %v", err)
	}
	// Reject an envelope we cannot honor before touching credentials or the network.
	if verr := validateRequest(req); verr != nil {
		log.Fatalf("Rejecting request: %v", verr)
	}
	refs := normalizeRefs(req)

	log.Printf("Found out the list of References is : %s\n", refs)

	haveConnect := os.Getenv("OP_CONNECT_HOST") != "" && os.Getenv("OP_CONNECT_TOKEN") != ""
	haveSA := os.Getenv("OP_SERVICE_ACCOUNT_TOKEN") != ""

	var vals map[string]string
	switch {
	case haveConnect:
		// Connect is primary; cap it below the overall deadline so a slow-but-alive
		// Connect server can't starve the Service Account fallback.
		connectCtx, cancelC := context.WithTimeout(parentCtx, *timeout*3/5)
		vals, err = GetSecretFromConnect(connectCtx, refs)
		cancelC()
		if err != nil {
			if haveSA && shouldFallbackToServiceAccount(err) && parentCtx.Err() == nil {
				log.Printf("Connect failed (%v); falling back to Service Account for all %d refs", err, len(refs))
				vals, err = GetSecretFromOP(parentCtx, refs)
				if err == nil {
					log.Printf("Served by: service-account (Connect had failed)")
				}
			}
			// Otherwise keep the Connect error and surface it below.
		} else {
			log.Printf("Served by: connect")
		}
	case haveSA:
		vals, err = GetSecretFromOP(parentCtx, refs)
		if err == nil {
			log.Printf("Served by: service-account")
		}
	default:
		log.Fatalln("Environment Variable(s) not found! To use Connect, set OP_CONNECT_HOST and OP_CONNECT_TOKEN. To use 1Password, set OP_SERVICE_ACCOUNT_TOKEN.")
	}
	if err != nil {
		log.Fatalf("Error retrieving secret: %s", err)
	}

	log.Printf("Got the secret values.")

	resp := Response{
		ProtocolVersion: req.ProtocolVersion,
		Values:          vals,
	}

	respData, err := json.Marshal(resp)
	if err != nil {
		log.Fatalf("Failed to generate JSON for output: %v", err)
	}
	log.Println("Outputting the response.")

	fmt.Println(string(respData))
}
