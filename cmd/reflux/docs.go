package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

// Several documents per client. The client's own document stays the main
// one; backups are further documents the node runs at the same time. With
// backups the node is a Session exit: every document is a carrier, and the
// client's flows are shared among the ones that reach it (docPriority); one
// that dies drops out. A Session exit serves Session apps only (a classic
// exit serves both, see nodeConf), so the client imports the new link.
//
// The encryption context is the client's first document for good: when
// the main document is removed, a backup takes its place and the context
// stays (Client.Context), so the app's profile goes on working over the
// backups without a new link.
//
// The owner prepares documents in a pool, docs-pool.txt ("type url" or
// "url" per line); the bot and the panel take backups from it.

// maxDocs leaves room for a full client: three mail.ru documents, Telemost,
// cups.online rooms, VK Teams and Jitsi. wantedDocs bounds the non-cups
// documents at 3 in total (the main one and two backups), and automatic
// backups never pass maxDocs.
const maxDocs = 7

// Doc is one document of a channel.
type Doc struct {
	Transport string `json:"transport"`
	URL       string `json:"url"`
}

// Docs are c's documents, the main one first.
func (c Client) Docs() []Doc {
	return append([]Doc{{Transport: c.Transport, URL: c.URL}}, c.Backups...)
}

// session: c's node runs as a Session exit — it has backups, or its main
// document changed and the context is no longer its URL.
func (c Client) session() bool { return len(c.Backups) > 0 || c.Context != "" }

// context is the channel's encryption context.
func (c Client) context() string {
	if c.Context != "" {
		return c.Context
	}
	return c.URL
}

// carrierNames name the documents' carriers for the node and the app:
// the type, numbered from the second document of a type on (mailru,
// mailru-2). A peer that names its carriers otherwise still matches
// them by type and document (PROTOCOL_NEGOTIATION.md).
func carrierNames(docs []Doc) []string {
	seen := map[string]int{}
	out := make([]string, len(docs))
	for i, d := range docs {
		seen[d.Transport]++
		out[i] = d.Transport
		if n := seen[d.Transport]; n > 1 {
			out[i] = fmt.Sprintf("%s-%d", d.Transport, n)
		}
	}
	return out
}

// docPriority is the priority of document i of docs: the same for all
// documents, so the node and the app share the client's flows among the
// documents that reach the peer and a dead one simply drops out. Since
// 2026-10-14 mail.ru lets a connection carry only about 9 KB/s; with
// distinct priorities (100, 90, ...) everything went over the main document
// and the others idled. A Yandex Telemost meeting is the fastest carrier
// (~245 KB/s on a mobile network against cups.online's ~50), so it gets
// 120 (telemost.go) and cups.online rooms keep 100 (cups.go); while either
// is present the rest stand by at 50.
func docPriority(docs []Doc, i int) int {
	if isTelemost(docs[i]) {
		return telemostPriority
	}
	if isCups(docs[i]) {
		return cupsPriority
	}
	if isVKTeams(docs[i]) {
		return vkteamsPriority
	}
	if isJitsi(docs[i]) {
		return jitsiPriority
	}
	for _, d := range docs {
		if isTelemost(d) || isCups(d) {
			return docsPriority
		}
		// A vkteams room pushes the rest to standby only once it stands
		// above them itself (vkteamsPriority > docsPriority): in standby
		// (50) it leaves the documents where they are.
		if isVKTeams(d) && vkteamsPriority > docsPriority {
			return docsPriority
		}
		// A jitsi room, like a vkteams room, pushes the rest to standby only
		// once it stands above them itself (jitsiPriority > docsPriority).
		if isJitsi(d) && jitsiPriority > docsPriority {
			return docsPriority
		}
	}
	return 100
}

// docsWanted is how many documents the document check gives an active
// client: the second keeps the channel when one dies, the third is for
// speed and comes only while the pool keeps poolReserve free documents
// for dead ones' replacements and new clients. A client with cups.online
// rooms (cups.go) runs over the rooms; its documents only stand by and
// bring the app new rooms, so docsWithCups of them do. Three beside the
// rooms share the mail.ru trickle of a weak LTE link further, while the
// pool keeps poolReserve free.
const (
	docsWanted   = 3
	docsWithCups = 3
	poolReserve  = 2
)

// wantedDocs is how many mail.ru (or Yandex) documents c should have.
func (c Client) wantedDocs() int {
	if c.cupsIndex() >= 0 {
		return docsWithCups
	}
	return docsWanted
}

// docUsers maps every document URL to the client using it, and to clients
// revoked less than docQuarantine ago: an old app may still reach for its
// document for a while, so it is not handed to anyone else that soon.
func (s Store) docUsers() (map[string]string, error) {
	users := map[string]string{}
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range clients {
		for _, d := range c.Docs() {
			users[d.URL] = c.Name
		}
	}
	revoked, _ := filepath.Glob(filepath.Join(s.Root, "revoked", "*", "client.json"))
	for _, p := range revoked {
		if at, ok := revokedAt(filepath.Base(filepath.Dir(p))); ok && time.Since(at) >= docQuarantine {
			continue
		}
		var c Client
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &c) == nil {
			for _, d := range c.Docs() {
				if _, ok := users[d.URL]; !ok {
					users[d.URL] = filepath.Base(filepath.Dir(p))
				}
			}
		}
	}
	return users, nil
}

// checkDoc: d is a document a client can be given — a known transport,
// a URL the node's .conf keeps intact, no other client's. A vkteams room is
// refused while this build has no carrier for it: a node skips the carrier,
// so the room would do nothing, and before that guard it stopped the node.
func (s Store) checkDoc(d Doc) error {
	if !transports[d.Transport] {
		return fmt.Errorf("unsupported transport %q (supported: %s)", d.Transport, strings.Join(supportedTransports(), ", "))
	}
	if d.Transport == vkteamsType && !vkteamsCarrierReady {
		return errVKTeamsNotReady
	}
	if err := validURL(d.URL); err != nil {
		return err
	}
	if d.Transport == vkteamsType {
		canon, err := vkteams.NormalizeRoom(d.URL)
		if err != nil {
			return err
		}
		if canon != d.URL {
			return fmt.Errorf("vkteams: room link must be the canonical form %s", canon)
		}
	}
	if d.Transport == jitsiType {
		if !jitsiCarrierReady {
			return errJitsiNotReady
		}
		canon, err := jitsi.NormalizeRoom(d.URL)
		if err != nil {
			return err
		}
		if canon != d.URL {
			return fmt.Errorf("jitsi: room link must be the canonical form %s", canon)
		}
	}
	clients, err := s.List()
	if err != nil {
		return err
	}
	for _, c := range clients {
		for _, o := range c.Docs() {
			if o.URL == d.URL {
				return fmt.Errorf("the document is already %s's: a document serves one channel", c.Name)
			}
		}
	}
	return nil
}

// AddDoc gives a client one more document, a backup after the others.
func (s Store) AddDoc(name string, d Doc) (Client, error) {
	c, err := s.Get(name)
	if err != nil {
		return Client{}, err
	}
	if len(c.Docs()) >= maxDocs {
		return Client{}, fmt.Errorf("%s has %d documents already, the most a client gets", name, maxDocs)
	}
	if d, err = normalizeDoc(d); err != nil {
		return Client{}, err
	}
	if err := s.checkDoc(d); err != nil {
		return Client{}, err
	}
	c.Backups = append(c.Backups, d)
	return c, s.Save(c)
}

// RemoveDoc takes the i-th document (0 is the main one) from a client.
// Without its main document, the first backup becomes the main one and
// the context stays.
func (s Store) RemoveDoc(name string, i int) (Client, error) {
	c, err := s.Get(name)
	if err != nil {
		return Client{}, err
	}
	docs := c.Docs()
	switch {
	case i < 0 || i >= len(docs):
		return Client{}, fmt.Errorf("%s has no document %d (it has %d)", name, i+1, len(docs))
	case len(docs) == 1:
		return Client{}, fmt.Errorf("%s has only this document: give it another first, or revoke the client", name)
	}
	ctx := c.context()
	docs = append(docs[:i:i], docs[i+1:]...)
	c.Transport, c.URL = docs[0].Transport, docs[0].URL
	c.Backups = append([]Doc(nil), docs[1:]...)
	if len(c.Backups) == 0 {
		c.Backups = nil
	}
	c.Context = ""
	if ctx != c.URL {
		c.Context = ctx
	}
	return c, s.Save(c)
}

// TakeDoc removes the i-th document at the owner's request (RemoveDoc); it
// goes back to the pool after a quarantine (docstate.go).
func (s Store) TakeDoc(name string, i int) (Client, error) {
	c, err := s.Get(name)
	if err != nil {
		return Client{}, err
	}
	docs := c.Docs()
	if c, err = s.RemoveDoc(name, i); err != nil {
		return c, err
	}
	if isCups(docs[i]) {
		// Rooms the owner took away do not come back on their own.
		c.NoCups = true
		return c, s.Save(c)
	}
	return c, s.quarantine([]Doc{docs[i]}, name, time.Now())
}

// ---- the pool ----

func (s Store) poolPath() string { return filepath.Join(s.Root, "docs-pool.txt") }

// pool reads the documents the owner prepared, in file order.
func (s Store) pool() ([]Doc, error) {
	f, err := os.Open(s.poolPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Doc
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		d, err := parseDoc(strings.Fields(line))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", s.poolPath(), n, err)
		}
		out = append(out, d)
	}
	return out, sc.Err()
}

// parseDoc reads "type url" or "url" (the type from the link).
func parseDoc(f []string) (Doc, error) {
	var d Doc
	switch len(f) {
	case 1:
		d = Doc{Transport: transportOf(f[0]), URL: f[0]}
	case 2:
		d = Doc{Transport: f[0], URL: f[1]}
	default:
		return Doc{}, errors.New(`expected "type url" or "url"`)
	}
	return normalizeDoc(d)
}

// poolDoc is a pool document and who uses it ("" when free), or why it
// may not be handed out (State: dead or quarantine, docstate.go).
type poolDoc struct {
	Doc
	User  string
	State *docState
}

// free: nobody uses it and it may be handed out.
func (d poolDoc) free() bool { return d.User == "" && d.State == nil }

func (s Store) poolStatus() ([]poolDoc, error) {
	docs, err := s.pool()
	if err != nil {
		return nil, err
	}
	users, err := s.docUsers()
	if err != nil {
		return nil, err
	}
	st, err := s.loadDocsState()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]poolDoc, len(docs))
	for i, d := range docs {
		out[i] = poolDoc{Doc: d, User: users[d.URL]}
		if st.blocked(d.URL, now) {
			out[i].State = st.Docs[d.URL]
		}
	}
	return out, nil
}

// freeDoc is the first free pool document for c: of its main document's
// type first (the pool's Yandex documents may hit SmartCaptcha).
func (s Store) freeDoc(c Client) (Doc, error) { return s.freeDocExcept(c, nil) }

// usable says whether d may be handed out: free, of a known transport
// this build runs (a vkteams room never goes through the documents pool: it
// is kept in the room pool, vkteams.go), a valid link and not one skip names.
func (d poolDoc) usable(skip func(url string) bool) bool {
	return d.free() && poolTransports(d.Transport) && validURL(d.URL) == nil && (skip == nil || !skip(d.URL))
}

// poolTransports says whether a pool document of this transport may be
// handed to a client: a known type, and not a vkteams room — rooms live in
// the room pool (vkteams/rooms.json) and are never given to a client while
// the carrier is not in the build.
func poolTransports(transport string) bool {
	return transports[transport] && transport != vkteamsType
}

// freeDocs counts the pool documents freeDocExcept may hand out.
func (s Store) freeDocs(skip func(url string) bool) (int, error) {
	docs, err := s.poolStatus()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, d := range docs {
		if d.usable(skip) {
			n++
		}
	}
	return n, nil
}

// freeDocExcept is freeDoc passing over the documents skip names.
func (s Store) freeDocExcept(c Client, skip func(url string) bool) (Doc, error) {
	docs, err := s.poolStatus()
	if err != nil {
		return Doc{}, err
	}
	var other *Doc
	for i := range docs {
		d := docs[i]
		if !d.usable(skip) {
			continue
		}
		if d.Transport == c.Transport {
			return d.Doc, nil
		}
		if other == nil {
			other = &docs[i].Doc
		}
	}
	if other != nil {
		return *other, nil
	}
	return Doc{}, fmt.Errorf("no free documents in %s: add some (reflux pool add <url>)", s.poolPath())
}

// addToPool appends documents the pool does not have yet; it returns how
// many went in.
func (s Store) addToPool(docs []Doc) (int, error) {
	have, err := s.pool()
	if err != nil {
		return 0, err
	}
	known := map[string]bool{}
	for _, d := range have {
		known[d.URL] = true
	}
	var b strings.Builder
	for _, d := range docs {
		if d.Transport == vkteamsType {
			return 0, errors.New("vkteams rooms are kept in the room pool (reflux vkteams create), not in docs-pool.txt")
		}
		if d.Transport == jitsiType {
			return 0, errors.New("jitsi rooms are kept in the room pool (reflux jitsi create), not in docs-pool.txt")
		}
		if !transports[d.Transport] {
			return 0, fmt.Errorf("unsupported transport %q for %s", d.Transport, d.URL)
		}
		if err := validURL(d.URL); err != nil {
			return 0, err
		}
		if !known[d.URL] {
			known[d.URL] = true
			fmt.Fprintf(&b, "%s %s\n", d.Transport, d.URL)
		}
	}
	if b.Len() == 0 {
		return 0, nil
	}
	f, err := os.OpenFile(s.poolPath(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return 0, err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	// Document links give access with a key: the owner's eyes only.
	return strings.Count(b.String(), "\n"), os.Chmod(s.poolPath(), 0o600)
}

// ---- commands ----

// cmdDocs lists, adds and removes a client's documents.
func cmdDocs(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("docs")
	transport := fs.String("transport", "", "carrier type of an added document (default: from the link)")
	noApply := fs.Bool("no-apply", false, "do not restart the node")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) == 0 {
		return errors.New("docs: name a client (reflux docs <name> [add <url|pool> | remove <n>])")
	}
	c, err := s.Get(pos[0])
	if err != nil {
		return err
	}
	switch {
	case len(pos) == 1:
		return printDocs(s, c, stdout)
	case pos[1] == "add" && len(pos) == 3:
		d := Doc{Transport: *transport, URL: pos[2]}
		if pos[2] == "pool" {
			if d, err = s.freeDoc(c); err != nil {
				return err
			}
		} else if d.Transport == "" {
			d.Transport = transportOf(d.URL)
		}
		if c, err = s.AddDoc(c.Name, d); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: document %d added (%s).\n", c.Name, len(c.Docs()), d.Transport)
	case pos[1] == "remove" && len(pos) == 3:
		n, err := strconv.Atoi(pos[2])
		if err != nil {
			return fmt.Errorf("docs remove: %q is not a document number", pos[2])
		}
		if c, err = s.TakeDoc(c.Name, n-1); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: document %d removed.\n", c.Name, n)
	default:
		return errors.New("docs: reflux docs <name> [add <url|pool> | remove <n>]")
	}
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	}
	if err := printDocs(s, c, stdout); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\nThe app needs the new link: reflux show %s\n", c.Name)
	return nil
}

// printDocs shows a client's documents and, from its node, how each one is
// doing: whether it reaches the client, its traffic since the node started
// and the flows it carries now (docstatus.go).
func printDocs(s Store, c Client, stdout io.Writer) error {
	mode := "classic exit (classic and Session apps)"
	if c.session() {
		mode = "Session exit (Session apps only)"
	}
	var live []docStatus
	online := false
	st, ok := nodeStatuses(s, activeClients([]Client{c}, time.Now()))[c.Name]
	if ok {
		live, online = docStatuses(c, st), st.Connected
	}
	fmt.Fprintf(stdout, "%s: %d document(s), %s\n", c.Name, len(c.Docs()), mode)
	for i, d := range c.Docs() {
		line := fmt.Sprintf("  %d  %-7s", i+1, d.Transport)
		if i < len(live) {
			if id := live[i].state(online); id != "" {
				line += fmt.Sprintf(" %-25s ↓%-8s ↑%-8s %d flow(s)", tr(langEN, id),
					humanBytes(live[i].down), humanBytes(live[i].up), live[i].flows)
			}
		}
		fmt.Fprintf(stdout, "%s\n     %s\n", strings.TrimRight(line, " "), d.URL)
	}
	if ok {
		fmt.Fprintf(stdout, "Traffic since the node started, %s ago; the client's flows are shared among the documents that reach it.\n",
			durationIn(langEN, time.Duration(st.UptimeMs)*time.Millisecond))
	}
	return nil
}

// cmdPool lists the pool or adds documents to it.
func cmdPool(s Store, args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "add" {
		var docs []Doc
		for _, a := range args[1:] {
			docs = append(docs, Doc{Transport: transportOf(a), URL: a})
		}
		if len(docs) == 0 {
			return errors.New("pool add: give document links")
		}
		n, err := s.addToPool(docs)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%d document(s) added to %s.\n", n, s.poolPath())
		return nil
	}
	if len(args) > 0 && args[0] == "check" {
		changes, changed, err := s.checkDocs(time.Now())
		if changed {
			if err := apply(s, stdout); err != nil {
				return err
			}
		}
		for _, ch := range changes {
			id, a := docChangeMessage(ch)
			fmt.Fprintln(stdout, stripTags(tr(langEN, id, a...)))
		}
		if err == nil && len(changes) == 0 {
			fmt.Fprintln(stdout, "Checked: no document died (one bad answer is not enough; it takes two checks in a row).")
		}
		return err
	}
	if len(args) > 0 && args[0] == "recheck" {
		back, still, err := s.recheckDead(args[1:], time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Back: %d (in the pool after %d h of quarantine), still dead: %d.\n", back, int(docQuarantine.Hours()), still)
		return nil
	}
	if len(args) > 0 {
		return errors.New("pool: reflux pool [add <url>... | check | recheck [<url>...]]")
	}
	docs, err := s.poolStatus()
	if err != nil {
		return err
	}
	st, err := s.loadDocsState()
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		fmt.Fprintf(stdout, "The pool is empty: reflux pool add <url>... (%s)\n", s.poolPath())
	}
	free := 0
	for _, d := range docs {
		user := "free"
		switch {
		case d.User != "":
			user = d.User
		case d.State != nil && d.State.State == stateQuarantine:
			user = "quarantine until " + d.State.Until.Local().Format("02.01 15:04")
		case d.State != nil:
			user = d.State.State
		default:
			free++
		}
		fmt.Fprintf(stdout, "  %-7s %-12s %s\n", d.Transport, user, d.URL)
	}
	if len(docs) > 0 {
		fmt.Fprintf(stdout, "%d of %d free.\n", free, len(docs))
	}
	if dead := st.deadDocs(); len(dead) > 0 {
		fmt.Fprintf(stdout, "\nDead (reflux pool recheck [<url>...] to check them again):\n")
		for _, d := range dead {
			whose := "from the pool"
			if d.Client != "" {
				whose = "was " + d.Client + "'s"
			}
			fmt.Fprintf(stdout, "  %-7s %-16s since %s  %s\n    %s\n", d.Transport, whose, d.Since.Local().Format("02.01 15:04"), d.URL, d.Reason)
		}
	}
	return nil
}

// stripTags drops the HTML tags of a bot message for the terminal.
func stripTags(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
		case r == '>':
			in = false
		case !in:
			b.WriteRune(r)
		}
	}
	return html.UnescapeString(b.String())
}
