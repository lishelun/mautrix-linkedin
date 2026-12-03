// Temporary CLI used to exercise linkedingo against a live account.
// It reuses the session stored by the bridge so cookie and TLS stack stay
// consistent (LinkedIn invalidates li_at when a cookie is used from a
// different TLS fingerprint).

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"

	_ "github.com/mattn/go-sqlite3"

	"go.mau.fi/mautrix-linkedin/pkg/linkedingo"
)

type loginMetadata struct {
	Cookies        *linkedingo.StringCookieJar `json:"cookies"`
	BrowserHeaders map[string][]string         `json:"browser_headers"`
}

func main() {
	dbPath := flag.String("db", "/tmp/mx/bridge/bridge.db", "path to the bridge sqlite database")
	profile := flag.String("profile", "", "target LinkedIn member id (ACoAA...)")
	note := flag.String("note", "", "optional invitation note (max 300 chars)")
	flag.Parse()

	if *profile == "" {
		fmt.Fprintln(os.Stderr, "missing -profile")
		os.Exit(2)
	}

	db, err := sql.Open("sqlite3", *dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "open db:", err)
		os.Exit(1)
	}
	defer db.Close()

	var selfID, rawMeta string
	err = db.QueryRow(`SELECT id, metadata FROM user_login LIMIT 1`).Scan(&selfID, &rawMeta)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read user_login:", err)
		os.Exit(1)
	}

	var meta loginMetadata
	if err = json.Unmarshal([]byte(rawMeta), &meta); err != nil {
		fmt.Fprintln(os.Stderr, "parse metadata:", err)
		os.Exit(1)
	}
	if meta.Cookies == nil {
		fmt.Fprintln(os.Stderr, "no cookies in metadata")
		os.Exit(1)
	}

	ctx := context.Background()
	client := linkedingo.NewClient(ctx, linkedingo.NewURN(selfID), meta.Cookies, "", "", "", linkedingo.Handlers{})
	if len(meta.BrowserHeaders) > 0 {
		client.SetBrowserHeaders(http.Header(meta.BrowserHeaders))
	}

	target := linkedingo.NewURN(*profile).AsFsdProfile()
	fmt.Printf("self=%s\ntarget=%s\n", selfID, target.String())

	if err = client.SendInvitation(ctx, target, *note); err != nil {
		fmt.Fprintln(os.Stderr, "send invitation failed:", err)
		os.Exit(1)
	}
	fmt.Println("invitation sent")
}
