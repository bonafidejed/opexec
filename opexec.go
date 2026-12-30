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
// (so it must not fall back); errFieldNotFound / errFieldAmbiguous come from our
// hand-rolled field/section matcher, which differs from 1Password's official
// Resolve used on the Service Account side (so it may be rescued there).
var (
	errReferenceInvalid = errors.New("invalid 1Password reference")
	errFieldNotFound    = errors.New("field not found on item")
	errFieldAmbiguous   = errors.New("ambiguous field match")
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

func GetSecretFromConnect(ctx context.Context, refs []string) (map[string]string, error) {
	vals := make(map[string]string)

	conn, err := connect.NewClientFromEnvironment()
	if err != nil {
		return vals, fmt.Errorf("OP Connect could not connect to the server because of: %w", err)
	}

	log.Println("OP Connect client initialized.")

	itemCache := make(map[string]*connectop.Item)

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return vals, fmt.Errorf("OP Connect cancelled before %s: %w", ref, err)
		}
		var refVault string
		var refItem string
		var refSection string
		var refField string

		if strings.HasPrefix(ref, "op://") {
			refSplit := strings.Split(strings.TrimPrefix(ref, "op://"), "/")
			switch len(refSplit) {
			case 3:
				refVault = refSplit[0]
				refItem = refSplit[1]
				refSection = ""
				refField = refSplit[2]
			case 4:
				refVault = refSplit[0]
				refItem = refSplit[1]
				refSection = refSplit[2]
				refField = refSplit[3]
			default:
				return vals, fmt.Errorf("OP Connect cannot continue, %s is not a valid 1Password reference string: %w", ref, errReferenceInvalid)
			}
		} else {
			return vals, fmt.Errorf("OP Connect cannot continue, %s is not a valid 1Password reference string: %w", ref, errReferenceInvalid)
		}

		cacheKey := refVault + "/" + refItem

		item, exists := itemCache[cacheKey]
		if !exists {
			// If it doesn't exist, fetch it from the Connect server. The SDK has
			// no context-aware methods, so bound the blocking call with ctx via
			// callWithDeadline so a hung Connect server can't block past the deadline.
			var ferr error
			item, ferr = callWithDeadline(ctx, func() (*connectop.Item, error) {
				return conn.GetItem(refItem, refVault)
			})
			if ferr != nil {
				return vals, fmt.Errorf("OP Connect could not retrieve the item for %s because of: %w", ref, ferr)
			}
			// Store the retrieved item in the cache for subsequent loops
			itemCache[cacheKey] = item
		}

		var idxs []int
		for i, field := range item.Fields {
			if field.Label != refField && field.ID != refField {
				continue
			}
			if refSection == "" {
				if field.Section != nil {
					if field.Section.ID != "add more" {
						continue
					}
				}
			} else {
				if field.Section == nil {
					continue
				}
				if field.Section.Label != refSection && field.Section.ID != refSection {
					continue
				}
			}
			idxs = append(idxs, i)
		}

		switch {
		case len(idxs) == 0:
			return vals, fmt.Errorf("OP Connect the [section/]field does not exist on %s: %w", ref, errFieldNotFound)
		case len(idxs) > 1:
			return vals, fmt.Errorf("OP Connect more than one field matched %s: %w", ref, errFieldAmbiguous)
		}

		idx := idxs[0]

		vals[ref] = item.Fields[idx].Value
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
	// Our matcher's field/section resolution differs from the official Resolve,
	// so give the Service Account path a chance to succeed.
	if errors.Is(err, errFieldNotFound) || errors.Is(err, errFieldAmbiguous) {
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

func main() {
	var err error

	log.SetOutput(os.Stderr)
	logToFile := flag.Bool("file", false, "write logs to opexec.log in addition to stderr")
	timeout := flag.Duration("timeout", 9*time.Second, "overall deadline for secret retrieval; keep below OpenClaw timeoutMs")
	flag.Parse()

	parentCtx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if *logToFile {
		f, err := os.OpenFile("opexec.log", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0666)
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

	var req Request
	err = json.Unmarshal(rawInput, &req)
	if err != nil {
		log.Fatalf("Unable to parse raw input as JSON: %v", err)
	}
	refs := req.IDs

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
		ProtocolVersion: 1,
		Values:          vals,
	}

	respData, err := json.Marshal(resp)
	if err != nil {
		log.Fatalf("Failed to generate JSON for output: %v", err)
	}
	log.Println("Outputting the response.")

	fmt.Println(string(respData))
}
