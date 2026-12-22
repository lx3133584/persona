package externalsourcestore_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/externalbinding/externalbindingadapt"
	"github.com/nwverse/persona/server/internal/assistant/externalsourcestore"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

type ref = assistantwire.ExternalRef
type node = assistantwire.ExternalRefNode

func open(t *testing.T) *repositorystore.Store {
	t.Helper()
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	return repositorystore.New(database)
}

func createTodo(t *testing.T, d *repositorystore.Store, id string) {
	t.Helper()
	now := time.Now()
	if err := d.CreateTodo(t.Context(), db.TodoRow{ID: id, Title: "Fixture", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
}

func createBinding(t *testing.T, d *externalsourcestore.Store, in assistantwire.ExternalBindingInput) assistantwire.ExternalBinding {
	t.Helper()
	saved, err := d.CreateExternalBinding(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func lookup(t *testing.T, d *externalsourcestore.Store, r ref) assistantwire.ExternalBindingLookup {
	t.Helper()
	path, err := externalbindingadapt.Path(r)
	if err != nil {
		t.Fatal(err)
	}
	found, err := d.LookupExternalBindings(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestExternalBindingManyToManyPersistenceAndDeletion(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	const todo = "binding_todo"
	createTodo(t, d, todo)
	group := ref{Provider: "lark", Container: node{Kind: "chat", ID: "group"}}
	topic := ref{Provider: "lark", Container: group.Container, Item: node{Kind: "thread", ID: "topic"}}
	mail := ref{Provider: "mail", Channel: "fixture-mail", Item: node{Kind: "thread", ID: "thread"}}
	bound := createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: group, TargetKind: "todo", TargetID: todo})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: group, TargetKind: "direction", TargetID: "direction_group"})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: topic, TargetKind: "direction", TargetID: "direction_topic"})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: mail, TargetKind: "todo", TargetID: todo})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: ref{Provider: "lark"}, TargetKind: "direction", TargetID: "direction_channel"})

	if _, err := d.CreateExternalBinding(ctx, bound.ExternalBindingInput); !errors.Is(err, externalsourcestore.ErrBindingExists) {
		t.Fatalf("duplicate binding: %v", err)
	}
	if _, err := d.CreateExternalBinding(ctx, assistantwire.ExternalBindingInput{ExternalRef: topic, TargetKind: "todo", TargetID: "missing"}); !errors.Is(err, db.ErrTodoNotFound) {
		t.Fatalf("binding to a missing to-do: %v", err)
	}

	next := open(t)
	got := lookup(t, next.Store, topic)
	if len(got.Matches) != 4 || got.Matches[0].TargetID != "direction_topic" || got.Matches[1].TargetID != "direction_group" ||
		got.Matches[2].TargetID != todo || got.Matches[3].TargetID != "direction_channel" || got.Matches[2].BindingID != bound.ID {
		t.Fatalf("many-to-many lookup order: %+v", got)
	}
	rows, err := next.ListExternalBindings(ctx, "todo", todo, "mail", nil)
	if err != nil || len(rows) != 1 || rows[0].ExternalRef != mail {
		t.Fatalf("combined filters: %+v, %v", rows, err)
	}
	rows, err = next.ListExternalBindings(ctx, "", "", "", &group)
	if err != nil || len(rows) != 2 {
		t.Fatalf("reference filter must be exact: %+v, %v", rows, err)
	}
	changed := bound.ExternalBindingInput
	changed.ExternalRef = topic
	changed.Policy.Mode = new(assistantwire.ExternalForwardMode("realtime"))
	updated, err := next.UpdateExternalBinding(ctx, bound.ID, changed)
	if err != nil || updated.ID != bound.ID || !reflect.DeepEqual(updated.ExternalBindingInput, changed) {
		t.Fatalf("update: %+v, %v", updated, err)
	}
	if err := next.DeleteExternalBinding(ctx, updated.ID); err != nil {
		t.Fatal(err)
	}
	if err := next.DeleteExternalBinding(ctx, updated.ID); !errors.Is(err, externalsourcestore.ErrBindingNotFound) {
		t.Fatalf("deleting absent binding: %v", err)
	}
	if err := next.DeleteTodo(ctx, todo); err != nil {
		t.Fatal(err)
	}
	if got := lookup(t, next.Store, mail); len(got.Matches) != 0 || got.Matches == nil {
		t.Fatalf("deleted to-do has a binding: %+v", got)
	}
}

func TestExternalLookupProjectsLegacyLarkTopicWithoutCopyingIt(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	const todo = "legacy_topic_todo"
	createTodo(t, d, todo)
	group := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_example"}}
	topic := ref{Provider: "lark", Container: group.Container, Item: node{Kind: "thread", ID: "omt_example"}}
	thread := db.TodoThread{Channel: "feishu", ChatID: "oc_example", ThreadID: "omt_example"}
	if err := d.SetTodoThread(ctx, todo, thread, time.Now()); err != nil {
		t.Fatal(err)
	}
	exact := func(got assistantwire.ExternalBindingLookup) []assistantwire.ExternalBindingMatch {
		return slices.DeleteFunc(got.Matches, func(m assistantwire.ExternalBindingMatch) bool { return m.ExternalRef != topic })
	}
	explicit := createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: topic, TargetKind: "todo", TargetID: todo})
	for _, store := range []*externalsourcestore.Store{d.Store, open(t).Store} {
		got := exact(lookup(t, store, topic))
		if len(got) != 2 || got[0].BindingID != explicit.ID ||
			got[1].Source != "lark_topic" || got[1].TargetID != todo || got[1].BindingID != "" {
			t.Fatalf("legacy topic matches: %+v", got)
		}
		path, err := externalbindingadapt.Path(topic)
		if err != nil {
			t.Fatal(err)
		}
		if configured, err := store.ConfiguredExternalRefs(ctx, path); err != nil || len(configured) != 0 {
			t.Fatalf("a projection enabled forwarding: %+v, %v", configured, err)
		}
		if routes, err := store.ExternalRoutingConfiguration(ctx, path); err != nil || len(exact(routes.Lookup)) != 2 {
			t.Fatalf("routing lookup: %+v, %v", routes, err)
		}
	}
	other := topic
	other.Channel = "2"
	if got := lookup(t, d.Store, other); len(got.Matches) != 0 {
		t.Fatalf("legacy thread matched another account: %+v", got)
	}
	if err := d.DeleteExternalBinding(ctx, explicit.ID); err != nil {
		t.Fatal(err)
	}
	if got := exact(lookup(t, d.Store, topic)); len(got) != 1 || got[0].TargetID != todo {
		t.Fatalf("removing an explicit link removed the legacy binding: %+v", got)
	}
	if _, err := d.ClearTodoThread(ctx, todo, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := exact(lookup(t, d.Store, topic)); len(got) != 0 {
		t.Fatalf("thread projection outlived the native link: %+v", got)
	}
}

func TestExternalScopedPoliciesPersistAndReset(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	channel := ref{Provider: "subscription", Channel: "fixture"}
	container := ref{Provider: channel.Provider, Channel: channel.Channel, Container: node{Kind: "source", ID: "feed"}}
	item := ref{Provider: channel.Provider, Channel: channel.Channel, Container: container.Container, Item: node{Kind: "item", ID: "post"}}
	id := createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: item, TargetKind: "direction", TargetID: "direction_policy",
		Policy: assistantwire.ExternalPolicy{ActionRole: new(assistantwire.ExternalActionRole("owner"))}}).ID
	for _, row := range []assistantwire.ExternalScopedPolicy{
		{ExternalRef: channel, Policy: assistantwire.ExternalPolicy{Mode: new(assistantwire.ExternalForwardMode("digest")), DigestIntervalMinutes: new(60)}},
		{ExternalRef: container, Policy: assistantwire.ExternalPolicy{DigestIntervalMinutes: new(20)}},
		{ExternalRef: item, Policy: assistantwire.ExternalPolicy{NewItemPolicy: new(assistantwire.ExternalNewItemPolicy("auto_todo"))}},
	} {
		if err := d.PutExternalSourcePolicy(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	next := open(t)
	resolve := func() assistantwire.ExternalEffectivePolicy {
		t.Helper()
		rows, binding, err := next.ExternalSourcePolicies(ctx, []ref{item, container, channel}, id)
		if err != nil || binding == nil {
			t.Fatalf("read policy and binding: %+v, %v", rows, err)
		}
		resolved, err := externalbindingadapt.Resolve(item, rows, binding)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	result := resolve()
	if *result.Policy.DigestIntervalMinutes != 20 || *result.Policy.NewItemPolicy != "auto_todo" ||
		result.Provenance.Mode.Source != "channel" || result.Provenance.DigestIntervalMinutes.Source != "container" ||
		result.Provenance.NewItemPolicy.Source != "item" || result.Provenance.ActionRole.BindingID != id {
		t.Fatalf("incorrect inherited policy: %+v", result)
	}
	if err := next.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{ExternalRef: container}); err != nil {
		t.Fatal(err)
	}
	if result = resolve(); *result.Policy.DigestIntervalMinutes != 60 || result.Provenance.DigestIntervalMinutes.Source != "channel" {
		t.Fatalf("reset failed to restore inheritance: %+v", result)
	}
}

func TestExternalLookupProjectsExistingRepositoryLinksAndLiveEdits(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	const (
		delivery   = "projection_delivery"
		referenced = "projection_reference"
		enterprise = "projection_enterprise"
		url        = "https://github.com/example/web/pull/17"
		issue      = "https://github.com/example/web/issues/17"
	)
	for _, id := range []string{delivery, referenced, enterprise} {
		createTodo(t, d, id)
	}
	// A verified report saves the default (delivery) role; a legacy import now saves a PR as a reference (#18206).
	seed, _, err := d.ImportTodoRepositoryLinks(ctx, delivery, []string{url, issue}, repositorystore.VerifiedReportSource)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ImportTodoRepositoryLinkDetails(ctx, referenced, []repository.LinkInput{{URL: url, Role: "reference"}}, "explicit"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ImportTodoRepositoryLinks(ctx, enterprise, []string{"https://git.example.com/example/web/pull/17"}, "explicit"); err != nil {
		t.Fatal(err)
	}
	github := ref{Provider: "github", Container: node{Kind: "repository", ID: "example/web"}}
	pr := ref{Provider: "github", Container: github.Container, Item: node{Kind: "pull_request", ID: "17"}}
	explicit := createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: pr, TargetKind: "todo", TargetID: delivery})
	repoBinding := createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: github, TargetKind: "direction", TargetID: "direction_repo"})

	got := lookup(t, d.Store, ref{Provider: "github", Channel: "http://www.github.com", Container: node{Kind: "REPOSITORY", ID: "Example/Web.git"}, Item: pr.Item})
	want := []assistantwire.ExternalBindingMatch{
		{ExternalRef: pr, TargetKind: "todo", TargetID: delivery, Source: "explicit", BindingID: explicit.ID},
		{ExternalRef: pr, TargetKind: "todo", TargetID: delivery, Source: "repository_link", RepositoryRole: "delivery"},
		{ExternalRef: pr, TargetKind: "todo", TargetID: referenced, Source: "repository_link", RepositoryRole: "reference"},
		{ExternalRef: github, TargetKind: "direction", TargetID: "direction_repo", Source: "explicit", BindingID: repoBinding.ID},
	}
	if !reflect.DeepEqual(got.Matches, want) || got.Path[0] != pr {
		t.Fatalf("projected and explicit lookup: %+v, want %+v", got, want)
	}
	if after, err := d.TodoRepositories(ctx, delivery); err != nil || !reflect.DeepEqual(seed, after) {
		t.Fatalf("projection changed repository state: %+v, %v", after, err)
	}
	issueRef := pr
	issueRef.Item.Kind = "issue"
	if matches := lookup(t, d.Store, issueRef).Matches; len(matches) != 2 || matches[0].TargetID != delivery || matches[0].RepositoryRole != "delivery" {
		t.Fatalf("issue and pull request collided: %+v", matches)
	}
	if _, err := d.SetTodoRepositoryLinkRole(ctx, delivery, url, "reference"); err != nil {
		t.Fatal(err)
	}
	if matches := lookup(t, open(t).Store, pr).Matches; len(matches) != 4 || matches[1].RepositoryRole != "reference" {
		t.Fatalf("stale role after restart: %+v", matches)
	}
	current, err := d.TodoRepositories(ctx, delivery)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.SetTodoRepositoryLinks(ctx, delivery, current.Repositories[0].RepoID, repository.LinksInput{
		ExpectedRevision: &current.Revision, Links: []repository.LinkInput{{URL: issue}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteTodo(ctx, referenced); err != nil {
		t.Fatal(err)
	}
	if matches := lookup(t, d.Store, pr).Matches; len(matches) != 2 || matches[0].Source != "explicit" || matches[1].TargetID != "direction_repo" {
		t.Fatalf("removed links stayed in projection: %+v", matches)
	}
	summary, err := d.ExternalSourceSummary(ctx, "github", new(assistantwire.ExternalChannelID("")), assistantwire.ExternalSummaryOpen)
	if err != nil || len(summary.Bindings) != 3 {
		t.Fatalf("summary for the public GitHub channel: %+v, %v", summary, err)
	}
	summary, err = d.ExternalSourceSummary(ctx, "github", new(assistantwire.ExternalChannelID("https://git.example.com")), assistantwire.ExternalSummaryOpen)
	if err != nil || len(summary.Bindings) != 1 || summary.Bindings[0].TargetID != enterprise {
		t.Fatalf("summary for the enterprise GitHub channel: %+v, %v", summary, err)
	}
}

func TestExternalSourceSummaryFiltersAndOrdersToDos(t *testing.T) {
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx := t.Context()
	// Use a separate database so the orphan fixture can bypass its foreign key.
	dsn, err := dbtest.Template(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	database, err := db.Open(ctx, dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	d := repositorystore.New(database)

	created := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, fixture := range []struct {
		id, title string
		age       time.Duration
		done      bool
	}{
		{"open_recent", "Prepare release", 4 * time.Hour, false},
		{"open_explicit", "Review the proposal", 3 * time.Hour, false},
		{"open_tied", "Check examples", 2 * time.Hour, false},
		{"open_linked", "Write notes", 2 * time.Hour, false},
		{"done_recent", "Check the draft", 5 * time.Hour, true},
		{"done_older", "Write the draft", time.Hour, true},
	} {
		todo := db.TodoRow{ID: fixture.id, Title: fixture.title, CreatedAt: created, UpdatedAt: created.Add(fixture.age)}
		if fixture.done {
			todo.DoneAt = &todo.UpdatedAt
		}
		if err := d.CreateTodo(ctx, todo); err != nil {
			t.Fatal(err)
		}
	}

	repo := ref{Provider: "github", Container: node{Kind: "repository", ID: "example/web"}}
	issue := func(number string) ref {
		r := repo
		r.Item = node{Kind: "issue", ID: assistantwire.ExternalRefID(number)}
		return r
	}
	bind := func(r ref, kind assistantwire.ExternalTargetKind, id assistantwire.ExternalTargetID) assistantwire.ExternalBindingID {
		return createBinding(t, d.Store, assistantwire.ExternalBindingInput{ExternalRef: r, TargetKind: kind, TargetID: id}).ID
	}
	shared := issue("17")
	// A direction can have the same ID as a completed to-do and still carries no to-do metadata.
	direction := bind(repo, "direction", "done_recent")
	explicitOpen := bind(issue("1"), "todo", "open_explicit")
	explicitDone := bind(shared, "todo", "done_recent")

	link := func(number, role string) repository.TaskLink {
		return repository.TaskLink{Kind: "issue", Number: number, CanonicalURL: "https://github.com/example/web/issues/" + number, Role: role}
	}
	seedLinks := func(tx pgx.Tx, id string, links ...repository.TaskLink) error {
		repos := []repository.TaskRepository{{
			SourceSnapshot: repository.SourceSnapshot{
				Identity: repository.Identity{Provider: "github", InstanceURL: "https://github.com", Path: "example/web"},
			},
			Links: links,
		}}
		_, err := tx.Exec(ctx, `INSERT INTO todo_repository_sets(todo_id, revision, repositories) VALUES ($1, 1, $2::jsonb)`, id, repos)
		return err
	}
	if err := d.Transaction(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `ALTER TABLE todo_repository_sets DROP CONSTRAINT todo_repository_sets_todo_id_fkey`); err != nil {
			return err
		}
		for _, fixture := range []struct {
			id    string
			links []repository.TaskLink
		}{
			{"open_recent", []repository.TaskLink{link("17", "reference"), link("17", "delivery")}},
			{"open_tied", []repository.TaskLink{link("5", "delivery")}},
			{"open_linked", []repository.TaskLink{link("17", "reference")}},
			{"done_recent", []repository.TaskLink{link("17", "reference"), link("17", "")}},
			{"done_older", []repository.TaskLink{link("3", "reference")}},
			{"missing_todo", []repository.TaskLink{link("3", "delivery")}},
		} {
			if err := seedLinks(tx, fixture.id, fixture.links...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	open := []assistantwire.ExternalBindingMatch{
		{ExternalRef: repo, TargetKind: "direction", TargetID: "done_recent", Source: "explicit", BindingID: direction},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "open_recent", Source: "repository_link", RepositoryRole: "delivery", TargetTitle: "Prepare release", TargetStatus: assistantwire.ExternalTargetOpen},
		{ExternalRef: issue("1"), TargetKind: "todo", TargetID: "open_explicit", Source: "explicit", BindingID: explicitOpen, TargetTitle: "Review the proposal", TargetStatus: assistantwire.ExternalTargetOpen},
		{ExternalRef: issue("5"), TargetKind: "todo", TargetID: "open_tied", Source: "repository_link", RepositoryRole: "delivery", TargetTitle: "Check examples", TargetStatus: assistantwire.ExternalTargetOpen},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "open_linked", Source: "repository_link", RepositoryRole: "reference", TargetTitle: "Write notes", TargetStatus: assistantwire.ExternalTargetOpen},
	}
	done := []assistantwire.ExternalBindingMatch{
		{ExternalRef: shared, TargetKind: "todo", TargetID: "done_recent", Source: "explicit", BindingID: explicitDone, TargetTitle: "Check the draft", TargetDone: true, TargetStatus: assistantwire.ExternalTargetCompleted},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "done_recent", Source: "repository_link", RepositoryRole: "delivery", TargetTitle: "Check the draft", TargetDone: true, TargetStatus: assistantwire.ExternalTargetCompleted},
		{ExternalRef: issue("3"), TargetKind: "todo", TargetID: "done_older", Source: "repository_link", RepositoryRole: "reference", TargetTitle: "Write the draft", TargetDone: true, TargetStatus: assistantwire.ExternalTargetCompleted},
	}
	for _, tc := range []struct {
		name     string
		provider assistantwire.ExternalProvider
		filter   assistantwire.ExternalSummaryFilter
		want     []assistantwire.ExternalBindingMatch
		omitted  int
	}{
		{"default", "", assistantwire.ExternalSummaryOpen, open, 3},
		{"include done", "github", assistantwire.ExternalSummaryAll, append(slices.Clone(open), done...), 0},
		{"done only", "github", assistantwire.ExternalSummaryDoneOnly, done, 0},
		{"another provider", "lark", assistantwire.ExternalSummaryOpen, []assistantwire.ExternalBindingMatch{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.ExternalSourceSummary(t.Context(), tc.provider, nil, tc.filter)
			if err != nil || !reflect.DeepEqual(got.Bindings, tc.want) || got.TotalCount != len(tc.want) ||
				got.OmittedDoneCount != tc.omitted || got.Page != nil {
				t.Fatalf("summary: %+v, %v\nwant bindings %+v, total %d, omitted %d", got, err, tc.want, len(tc.want), tc.omitted)
			}

			total := len(tc.want)
			for _, window := range []assistantwire.ExternalSummaryWindow{
				{Limit: 2},
				{Limit: 2, Offset: 1},
				{Limit: 2, Offset: max(0, total-1)},
				{Limit: 2, Offset: total},
				{Limit: 2, Offset: total + 1},
			} {
				got, err := d.ExternalSourceSummaryPage(t.Context(), tc.provider, nil, tc.filter, window)
				start := min(window.Offset, total)
				end := min(start+window.Limit, total)
				want := tc.want[start:end]
				page := assistantwire.ExternalSummaryPage{Limit: window.Limit, Offset: window.Offset, Total: total, HasMore: end < total}
				if err != nil || !reflect.DeepEqual(got.Bindings, want) || !got.DoneOnlySupported ||
					got.TotalCount != len(want) || got.OmittedDoneCount != tc.omitted || got.Page == nil || *got.Page != page {
					t.Fatalf("window %+v: got summary %+v and page %v (%v), want bindings %+v, page %+v and omitted %d",
						window, got, got.Page, err, want, page, tc.omitted)
				}
			}
		})
	}

	wantLookup := []assistantwire.ExternalBindingMatch{
		{ExternalRef: shared, TargetKind: "todo", TargetID: "done_recent", Source: "explicit", BindingID: explicitDone},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "done_recent", Source: "repository_link", RepositoryRole: "delivery"},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "done_recent", Source: "repository_link", RepositoryRole: "reference"},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "open_linked", Source: "repository_link", RepositoryRole: "reference"},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "open_recent", Source: "repository_link", RepositoryRole: "delivery"},
		{ExternalRef: shared, TargetKind: "todo", TargetID: "open_recent", Source: "repository_link", RepositoryRole: "reference"},
		{ExternalRef: repo, TargetKind: "direction", TargetID: "done_recent", Source: "explicit", BindingID: direction},
	}
	if got := lookup(t, d.Store, shared); !reflect.DeepEqual(got.Matches, wantLookup) {
		t.Fatalf("lookup: %+v, want matches %+v", got, wantLookup)
	}
}

func TestExternalSourceSummaryUsesClosedForGood(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	const instance = "https://git.example.org"
	const title = "Run the release check"
	item := ref{
		Provider: "github", Channel: instance,
		Container: node{Kind: "repository", ID: "example/web"},
		Item:      node{Kind: "issue", ID: "23"},
	}
	var openMatches, closedMatches []assistantwire.ExternalBindingMatch
	at := time.Date(2025, time.January, 1, 1, 0, 0, 0, time.UTC)
	for i, fixture := range []struct {
		id        assistantwire.ExternalTargetID
		doneBy    string
		ledger    string
		cancelled bool
	}{
		{id: "failed_cancelled", doneBy: db.DoneByCancelled, cancelled: true},
		{id: "failed_legacy_cancelled", doneBy: db.DoneByReview, ledger: "cancelled", cancelled: true},
		{id: "failed_awaiting_retry"},
		{id: "failed_with_stale_cancellation", ledger: "cancelled"},
	} {
		failedAt := at.Add(-time.Duration(i) * time.Minute)
		// The row a failed start leaves, cancelled afterwards or not, as stored: FailTodo refuses a to-do that is
		// already closed (#18538), so the fixture cannot fail one it created cancelled.
		todo := db.TodoRow{ID: string(fixture.id), Title: title, DoneBy: fixture.doneBy, DoneAt: &failedAt,
			StartError: "The agent did not start", CreatedAt: at.Add(-time.Hour), UpdatedAt: failedAt}
		if err := d.CreateTodo(ctx, todo); err != nil {
			t.Fatal(err)
		}
		if fixture.ledger != "" {
			if err := d.PutTodoSupervision(ctx, db.TodoSupervisionRow{
				TodoID: todo.ID, Supervisor: "fixture", State: fixture.ledger, UpdatedAt: failedAt,
			}); err != nil {
				t.Fatal(err)
			}
		}
		binding := createBinding(t, d.Store, assistantwire.ExternalBindingInput{
			ExternalRef: item, TargetKind: "todo", TargetID: fixture.id,
		})
		if _, _, err := d.ImportTodoRepositoryLinks(ctx, todo.ID, []string{instance + "/example/web/issues/23"}, "explicit"); err != nil {
			t.Fatal(err)
		}

		status := assistantwire.ExternalTargetOpen
		if fixture.cancelled {
			status = assistantwire.ExternalTargetCancelled
		}
		explicit := assistantwire.ExternalBindingMatch{
			ExternalRef: item, Source: "explicit", BindingID: binding.ID, TargetKind: "todo",
			TargetID: fixture.id, TargetTitle: title, TargetDone: fixture.cancelled, TargetStatus: status,
		}
		projected := explicit
		projected.Source, projected.BindingID, projected.RepositoryRole = "repository_link", "", "delivery"
		if fixture.cancelled {
			closedMatches = append(closedMatches, explicit, projected)
		} else {
			openMatches = append(openMatches, explicit, projected)
		}
	}

	for _, tc := range []struct {
		name     string
		filter   assistantwire.ExternalSummaryFilter
		bindings []assistantwire.ExternalBindingMatch
		omitted  int
	}{
		{"open only", assistantwire.ExternalSummaryOpen, openMatches, 4},
		{"include done", assistantwire.ExternalSummaryAll, append(slices.Clone(openMatches), closedMatches...), 0},
		{"done only", assistantwire.ExternalSummaryDoneOnly, closedMatches, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.ExternalSourceSummary(t.Context(), "github", new(assistantwire.ExternalChannelID(instance)), tc.filter)
			if err != nil || !reflect.DeepEqual(got.Bindings, tc.bindings) ||
				got.TotalCount != len(tc.bindings) || got.OmittedDoneCount != tc.omitted {
				t.Fatalf("summary: %+v, %v\nwant bindings %+v, total %d, omitted %d", got, err, tc.bindings, len(tc.bindings), tc.omitted)
			}
		})
	}
}

func TestExternalInboxCaptureRefsMatchesLayer1HardRulePolicies(t *testing.T) {
	d := open(t)
	ctx := t.Context()

	chatRef := func(id string) ref {
		return ref{Provider: "lark", Container: node{Kind: "chat", ID: assistantwire.ExternalRefID(id)}}
	}

	bindingSilent := chatRef("oc_pg_binding_silent")
	bindingTarget := chatRef("oc_pg_binding_target")
	bindingSilentFalse := chatRef("oc_pg_binding_silent_false")
	policySilent := chatRef("oc_pg_policy_silent")
	policyTarget := chatRef("oc_pg_policy_target")
	policySilentFalse := chatRef("oc_pg_policy_silent_false")
	unconfigured := chatRef("oc_pg_unconfigured")

	createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: bindingSilent, TargetKind: "direction", TargetID: "dir_silent",
		Policy: assistantwire.ExternalPolicy{
			SilentRoute: assistantwire.ExternalBool(true),
			Priority:    new(50),
			PreFilter: &assistantwire.ExternalPreFilter{
				ChatKinds: []assistantwire.ExternalChatKind{assistantwire.ExternalChatGroup},
				AtMe:      assistantwire.ExternalBool(true),
				Exclude:   &assistantwire.ExternalPreFilterExclude{Keywords: []string{"dry-run"}},
			},
		},
	})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: bindingTarget, TargetKind: "direction", TargetID: "dir_target",
		Policy: assistantwire.ExternalPolicy{
			TargetConversation: &assistantwire.ExternalRouteTarget{MachineID: "server", SessionID: "s_conv_1"},
		},
	})
	createBinding(t, d.Store, assistantwire.ExternalBindingInput{
		ExternalRef: bindingSilentFalse, TargetKind: "direction", TargetID: "dir_false",
		Policy: assistantwire.ExternalPolicy{
			SilentRoute: assistantwire.ExternalBool(false),
		},
	})
	if err := d.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: policySilent,
		Policy:      assistantwire.ExternalPolicy{SilentRoute: assistantwire.ExternalBool(true)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: policyTarget,
		Policy: assistantwire.ExternalPolicy{
			TargetConversation: &assistantwire.ExternalRouteTarget{MachineID: "server", SessionID: "s_policy_1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: policySilentFalse,
		Policy:      assistantwire.ExternalPolicy{SilentRoute: assistantwire.ExternalBool(false)},
	}); err != nil {
		t.Fatal(err)
	}

	all := []ref{bindingSilent, bindingTarget, bindingSilentFalse, policySilent, policyTarget, policySilentFalse, unconfigured}
	scoped, watched, err := d.ExternalInboxCaptureRefs(ctx, all)
	if err != nil {
		t.Fatalf("ExternalInboxCaptureRefs: %v", err)
	}
	if len(watched) != 0 {
		t.Fatalf("unexpected watched refs: %+v", watched)
	}
	wantScoped := []ref{bindingSilent, bindingTarget, policySilent, policyTarget}
	if !reflect.DeepEqual(scoped, wantScoped) {
		t.Fatalf("scoped refs = %+v, want %+v", scoped, wantScoped)
	}

	// Verify full v2 Layer-1 jsonb round-trip via ExternalRoutingConfiguration.
	cfg, err := d.ExternalRoutingConfiguration(ctx, []ref{bindingSilent, {Provider: "lark"}})
	if err != nil {
		t.Fatalf("ExternalRoutingConfiguration: %v", err)
	}
	idx := slices.IndexFunc(cfg.Bindings, func(b assistantwire.ExternalBinding) bool {
		return b.ExternalRef == bindingSilent && b.TargetID == "dir_silent"
	})
	if idx < 0 {
		t.Fatalf("bindingSilent missing from ExternalRoutingConfiguration: %+v", cfg.Bindings)
	}
	p := cfg.Bindings[idx].Policy
	if p.SilentRoute == nil || !bool(*p.SilentRoute) || p.Priority == nil || *p.Priority != 50 ||
		p.PreFilter == nil || p.PreFilter.AtMe == nil || !bool(*p.PreFilter.AtMe) ||
		p.PreFilter.Exclude == nil || !slices.Equal(p.PreFilter.Exclude.Keywords, []string{"dry-run"}) {
		t.Fatalf("v2 jsonb policy round-trip lost fields: %+v", p)
	}
}

// TestV2PolicyEnvelopeFailClosedOnLegacyManager verifies H6 + L3 directly against Postgres 16:
// any policy using v2 fields is stored behind a 6-field invalid v1 sentinel envelope
// (mode/delivery_route/action_role/new_item_policy="v2_only", digest_interval_minutes=-1,
// pre_filter.kinds=[""], plus v2_policy:{...}) so a downgraded pre-v2 (5d3d3bc) Manager's layered
// Resolve fails closed across EVERY hierarchy combination (including v2 parent + classic realtime
// child binding, v2 binding + classic realtime parent, and after legacy BindInboxTaskTx merges
// outer top-level keys), while new Managers round-trip, restore the sentinel shell on
// BindInboxTaskTx, and CAS cleanly on both canonical and legacy-merged rows.
func TestV2PolicyEnvelopeFailClosedOnLegacyManager(t *testing.T) {
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx := t.Context()
	database, err := db.Open(ctx, dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	store := externalsourcestore.New(database)

	// Independent frozen 5d3d3bc v1 ExternalPolicy parser + layered Resolve (channel -> container -> item -> binding).
	type legacyPreFilter struct {
		Kinds    []string `json:"kinds,omitempty"`
		Keywords []string `json:"keywords,omitempty"`
		Mentions []string `json:"mentions,omitempty"`
		Senders  []string `json:"senders,omitempty"`
	}
	type legacyPolicy struct {
		Mode                  *string          `json:"mode,omitempty"`
		DigestIntervalMinutes *int             `json:"digest_interval_minutes,omitempty"`
		DeliveryRoute         *string          `json:"delivery_route,omitempty"`
		ActionRole            *string          `json:"action_role,omitempty"`
		NewItemPolicy         *string          `json:"new_item_policy,omitempty"`
		PreFilter             *legacyPreFilter `json:"pre_filter,omitempty"`
	}
	parseLegacyPolicy := func(raw []byte) (legacyPolicy, error) {
		var p legacyPolicy
		if err := json.Unmarshal(raw, &p); err != nil {
			return p, err
		}
		if p.Mode != nil {
			switch *p.Mode {
			case "off", "realtime", "digest", "on_demand":
			default:
				return p, fmt.Errorf("mode.invalid: %q", *p.Mode)
			}
		}
		if p.DigestIntervalMinutes != nil {
			if *p.DigestIntervalMinutes < 1 || *p.DigestIntervalMinutes > 365*24*60 {
				return p, fmt.Errorf("digest_interval.invalid: %d", *p.DigestIntervalMinutes)
			}
			if p.Mode != nil && *p.Mode != "digest" {
				return p, fmt.Errorf("digest_interval.requires_digest")
			}
		}
		if p.DeliveryRoute != nil {
			switch *p.DeliveryRoute {
			case "auto", "supervisor_first", "agent_if_live":
			default:
				return p, fmt.Errorf("delivery_route.invalid: %q", *p.DeliveryRoute)
			}
		}
		if p.ActionRole != nil {
			switch *p.ActionRole {
			case "owner", "fyi":
			default:
				return p, fmt.Errorf("action_role.invalid: %q", *p.ActionRole)
			}
		}
		if p.NewItemPolicy != nil {
			switch *p.NewItemPolicy {
			case "ask_owner", "auto_todo":
			default:
				return p, fmt.Errorf("new_item_policy.invalid: %q", *p.NewItemPolicy)
			}
		}
		if p.PreFilter != nil {
			for _, list := range [][]string{p.PreFilter.Kinds, p.PreFilter.Keywords, p.PreFilter.Mentions, p.PreFilter.Senders} {
				if len(list) > 32 {
					return p, fmt.Errorf("filter.terms.limit")
				}
				for _, term := range list {
					if strings.TrimSpace(term) == "" || len(term) > 256 {
						return p, fmt.Errorf("filter.term.invalid: %q", term)
					}
				}
			}
		}
		return p, nil
	}
	resolveLegacyLayered := func(layerRawJSON ...[]byte) (legacyPolicy, error) {
		var eff legacyPolicy
		for _, raw := range layerRawJSON {
			if len(raw) == 0 {
				continue
			}
			layer, err := parseLegacyPolicy(raw)
			if err != nil {
				return legacyPolicy{}, err
			}
			if layer.Mode != nil {
				eff.Mode = layer.Mode
			}
			if layer.DigestIntervalMinutes != nil {
				eff.DigestIntervalMinutes = layer.DigestIntervalMinutes
			}
			if layer.DeliveryRoute != nil {
				eff.DeliveryRoute = layer.DeliveryRoute
			}
			if layer.ActionRole != nil {
				eff.ActionRole = layer.ActionRole
			}
			if layer.NewItemPolicy != nil {
				eff.NewItemPolicy = layer.NewItemPolicy
			}
			if layer.PreFilter != nil {
				eff.PreFilter = layer.PreFilter
			}
		}
		return eff, nil
	}

	rt := assistantwire.ExternalForwardMode("realtime")
	ownerRole := assistantwire.ExternalActionRole("owner")
	providerRef := ref{Provider: "lark"}
	// Classic v1 parent policy stays flat JSON and resolves cleanly on legacy 5d3d3bc Manager.
	if err := store.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: providerRef,
		Policy:      assistantwire.ExternalPolicy{Mode: &rt},
	}); err != nil {
		t.Fatal(err)
	}
	var parentRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, providerRef).Scan(&parentRaw); err != nil {
		t.Fatal(err)
	}
	var parentMap map[string]any
	if err := json.Unmarshal(parentRaw, &parentMap); err != nil {
		t.Fatal(err)
	}
	if _, wrapped := parentMap["v2_policy"]; wrapped {
		t.Fatalf("classic v1 policy should stay flat JSON, got %s", parentRaw)
	}
	if eff, err := resolveLegacyLayered(parentRaw); err != nil || eff.Mode == nil || *eff.Mode != "realtime" {
		t.Fatalf("classic v1 policy failed legacy Resolve: eff=%+v err=%v", eff, err)
	}

	// H6 Scenario 1: v2 container policy + classic realtime child binding -> legacy layered Resolve MUST fail closed!
	v2Container := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_h6_parent_v2"}}
	v2ContainerPol := assistantwire.ExternalPolicy{
		Mode:      &rt,
		PreFilter: &assistantwire.ExternalPreFilter{Exclude: &assistantwire.ExternalPreFilterExclude{Keywords: []string{"secret"}}},
	}
	if err := store.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: v2Container,
		Policy:      v2ContainerPol,
	}); err != nil {
		t.Fatal(err)
	}
	classicChild := createBinding(t, store, assistantwire.ExternalBindingInput{
		ExternalRef: v2Container, TargetKind: "direction", TargetID: "dir_h6_child",
		Policy: assistantwire.ExternalPolicy{Mode: &rt, ActionRole: &ownerRole},
	})
	var v2ContainerRaw, classicChildRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, v2Container).Scan(&v2ContainerRaw); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, classicChild.ID).Scan(&classicChildRaw); err != nil {
		t.Fatal(err)
	}
	if eff, err := resolveLegacyLayered(parentRaw, v2ContainerRaw, classicChildRaw); err == nil {
		t.Fatalf("H6 legacy Resolve did NOT fail closed on v2 parent + classic realtime child: eff=%+v raw=%s", eff, v2ContainerRaw)
	}
	// New Manager CAS on v2 scoped policy succeeds, and stale before fails with ErrChangeStale.
	v2ContainerUpdated := v2ContainerPol
	v2ContainerUpdated.Priority = new(15)
	if err := store.ChangeExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: v2Container, Policy: v2ContainerUpdated,
	}, v2ContainerPol); err != nil {
		t.Fatalf("ChangeExternalSourcePolicy CAS on v2 policy failed: %v", err)
	}
	if err := store.ChangeExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
		ExternalRef: v2Container, Policy: v2ContainerPol,
	}, v2ContainerPol); !errors.Is(err, externalsourcestore.ErrChangeStale) {
		t.Fatalf("ChangeExternalSourcePolicy with stale before = %v, want ErrChangeStale", err)
	}

	// H6 Scenario 2: All v2 binding shapes fail closed on legacy Resolve even with classic parent,
	// AND even after a simulated legacy BindInboxTaskTx (policy || {"mode":"realtime","action_role":"owner"}).
	cases := []struct {
		name   string
		chatID string
		policy assistantwire.ExternalPolicy
	}{
		{
			name:   "realtime_with_exclude",
			chatID: "oc_r3h8_exclude",
			policy: assistantwire.ExternalPolicy{
				Mode:       &rt,
				ActionRole: &ownerRole,
				PreFilter:  &assistantwire.ExternalPreFilter{Exclude: &assistantwire.ExternalPreFilterExclude{Keywords: []string{"confidential"}}},
			},
		},
		{
			name:   "child_with_at_me_and_chat_kinds",
			chatID: "oc_r3h8_atme_kinds",
			policy: assistantwire.ExternalPolicy{
				PreFilter: &assistantwire.ExternalPreFilter{
					AtMe:      assistantwire.ExternalBool(true),
					ChatKinds: []assistantwire.ExternalChatKind{assistantwire.ExternalChatGroup},
				},
			},
		},
		{
			name:   "target_conversation_and_silent_route",
			chatID: "oc_r3h8_target_silent",
			policy: assistantwire.ExternalPolicy{
				SilentRoute:        assistantwire.ExternalBool(true),
				TargetConversation: &assistantwire.ExternalRouteTarget{MachineID: "server", SessionID: "s_v2"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			chat := ref{Provider: "lark", Container: node{Kind: "chat", ID: assistantwire.ExternalRefID(tc.chatID)}}
			created := createBinding(t, store, assistantwire.ExternalBindingInput{
				ExternalRef: chat, TargetKind: "direction", TargetID: "dir_r3h8", Policy: tc.policy,
			})
			var raw []byte
			if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, created.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if eff, err := resolveLegacyLayered(parentRaw, raw); err == nil {
				t.Fatalf("H6 legacy layered Resolve did not fail closed on %s: eff=%+v raw=%s", tc.name, eff, raw)
			}
			// Simulate legacy 5d3d3bc BindInboxTaskTx doing `policy = policy || '{"mode":"realtime","action_role":"owner"}'`:
			// remaining outer sentinels MUST still fail closed on legacy Resolve, AND new Manager CAS must still succeed!
			if err := database.Transaction(ctx, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE assistant_external_bindings SET policy = policy || '{"mode":"realtime","action_role":"owner"}'::jsonb WHERE id = $1`, created.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var mixedRaw []byte
			if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, created.ID).Scan(&mixedRaw); err != nil {
				t.Fatal(err)
			}
			if eff, err := resolveLegacyLayered(parentRaw, mixedRaw); err == nil {
				t.Fatalf("H6 legacy Resolve did NOT fail closed after legacy BindInboxTaskTx overwrite on %s: eff=%+v raw=%s", tc.name, eff, mixedRaw)
			}
			// Verify new Manager reads back the exact v2 policy and CAS update succeeds even on legacy-merged row!
			cfg, err := store.ExternalRoutingConfiguration(ctx, []ref{chat, providerRef})
			if err != nil {
				t.Fatal(err)
			}
			idx := slices.IndexFunc(cfg.Bindings, func(b assistantwire.ExternalBinding) bool { return b.ID == created.ID })
			if idx < 0 || !reflect.DeepEqual(cfg.Bindings[idx].Policy, tc.policy) {
				t.Fatalf("new Manager round-trip mismatch: got=%+v want=%+v", cfg.Bindings, tc.policy)
			}
			updated := cfg.Bindings[idx].ExternalBindingInput
			updated.Policy.Priority = new(42)
			if err := store.ChangeExternalBinding(ctx, cfg.Bindings[idx], &updated); err != nil {
				t.Fatalf("H6 ChangeExternalBinding CAS failed on legacy-merged v2 row: %v", err)
			}
			// And a stale CAS with old before MUST still fail with ErrChangeStale.
			if err := store.ChangeExternalBinding(ctx, cfg.Bindings[idx], &updated); !errors.Is(err, externalsourcestore.ErrChangeStale) {
				t.Fatalf("H6 stale ChangeExternalBinding = %v, want ErrChangeStale", err)
			}
		})
	}

	// H6 Scenario 3: New BindInboxTaskTx on an existing v2 todo binding preserves v2_policy AND
	// restores the canonical 6-field sentinel shell so legacy Resolve still fails closed.
	todoChat := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_h6_bind_inbox_task"}}
	createTodo(t, repositorystore.New(database), "todo_h6_bind")
	v2TodoBinding := createBinding(t, store, assistantwire.ExternalBindingInput{
		ExternalRef: todoChat, TargetKind: "todo", TargetID: "todo_h6_bind",
		Policy: assistantwire.ExternalPolicy{
			SilentRoute: assistantwire.ExternalBool(true),
			PreFilter:   &assistantwire.ExternalPreFilter{AtMe: assistantwire.ExternalBool(true)},
		},
	})
	// Dirty the outer shell as if an old Manager wrote to it, then run new BindInboxTaskTx.
	if err := database.Transaction(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE assistant_external_bindings SET policy = policy || '{"mode":"realtime"}'::jsonb WHERE id = $1`, v2TodoBinding.ID); err != nil {
			return err
		}
		_, err := externalsourcestore.BindInboxTaskTx(ctx, tx, assistantwire.ExternalBindingInput{
			ExternalRef: todoChat, TargetKind: "todo", TargetID: "todo_h6_bind",
			Policy: assistantwire.ExternalPolicy{ActionRole: &ownerRole},
		})
		return err
	}); err != nil {
		t.Fatalf("BindInboxTaskTx on v2 row failed: %v", err)
	}
	var afterBindRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, v2TodoBinding.ID).Scan(&afterBindRaw); err != nil {
		t.Fatal(err)
	}
	if eff, err := resolveLegacyLayered(parentRaw, afterBindRaw); err == nil {
		t.Fatalf("H6 BindInboxTaskTx failed to keep sentinel shell fail-closed on legacy Resolve: eff=%+v raw=%s", eff, afterBindRaw)
	}
	cfgTodo, err := store.ExternalRoutingConfiguration(ctx, []ref{todoChat, providerRef})
	if err != nil {
		t.Fatal(err)
	}
	todoIdx := slices.IndexFunc(cfgTodo.Bindings, func(b assistantwire.ExternalBinding) bool { return b.ID == v2TodoBinding.ID })
	if todoIdx < 0 || cfgTodo.Bindings[todoIdx].Policy.SilentRoute == nil || !bool(*cfgTodo.Bindings[todoIdx].Policy.SilentRoute) ||
		cfgTodo.Bindings[todoIdx].Policy.ActionRole == nil || *cfgTodo.Bindings[todoIdx].Policy.ActionRole != ownerRole ||
		cfgTodo.Bindings[todoIdx].Policy.PreFilter == nil || cfgTodo.Bindings[todoIdx].Policy.PreFilter.AtMe == nil || !bool(*cfgTodo.Bindings[todoIdx].Policy.PreFilter.AtMe) {
		t.Fatalf("H6 BindInboxTaskTx lost v2_policy fields or failed to merge action_role: %+v", cfgTodo.Bindings)
	}

	// R5-H4 Scenario 4: Even if a downgraded 5d3d3bc Manager runs BindInboxTaskTx with ALL 6 valid v1 fields
	// (mode="digest", digest_interval_minutes=5, delivery_route="auto", action_role="owner", new_item_policy="ask_owner",
	// pre_filter={"keywords":["deploy"]}) overwriting all 6 top-level sentinels on assistant_external_bindings,
	// the synchronized v2_binding_guard row on assistant_external_source_policies STILL forces 5d3d3bc Resolve
	// to fail closed, while new Managers hide the empty guard row, keep exclude=["confidential"], CAS-repair cleanly,
	// and remove the guard row when the last v2 todo binding is deleted.
	todoChat6 := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_r5h4_full6_v1"}}
	createTodo(t, repositorystore.New(database), "todo_r5h4_full6")
	v2Full6 := createBinding(t, store, assistantwire.ExternalBindingInput{
		ExternalRef: todoChat6, TargetKind: "todo", TargetID: "todo_r5h4_full6",
		Policy: assistantwire.ExternalPolicy{
			SilentRoute: assistantwire.ExternalBool(true),
			PreFilter:   &assistantwire.ExternalPreFilter{Exclude: &assistantwire.ExternalPreFilterExclude{Keywords: []string{"confidential"}}},
		},
	})
	// Empty guard row must be invisible to new Managers' policy reads.
	pols, _, err := store.ExternalSourcePolicies(ctx, []ref{todoChat6}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pols) != 0 {
		t.Fatalf("R5-H4 hidden v2_binding_guard leaked into ExternalSourcePolicies: %+v", pols)
	}
	// Simulate 5d3d3bc BindInboxTaskTx overwriting ALL 6 outer v1 keys on assistant_external_bindings.
	const full6V1 = `{"mode":"digest","digest_interval_minutes":5,"delivery_route":"auto","action_role":"owner","new_item_policy":"ask_owner","pre_filter":{"keywords":["deploy"]}}`
	if err := database.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE assistant_external_bindings SET policy = policy || $2::jsonb WHERE id = $1`, v2Full6.ID, full6V1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var guardPolicyRaw, overwrittenBindingRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, todoChat6).Scan(&guardPolicyRaw); err != nil {
		t.Fatalf("R5-H4 missing v2_binding_guard policy row: %v", err)
	}
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, v2Full6.ID).Scan(&overwrittenBindingRaw); err != nil {
		t.Fatal(err)
	}
	// Legacy 5d3d3bc layered Resolve over (parent policy, container guard policy, binding) MUST fail closed!
	if eff, err := resolveLegacyLayered(parentRaw, guardPolicyRaw, overwrittenBindingRaw); err == nil {
		t.Fatalf("R5-H4 legacy Resolve accepted full-6-field v1 rebind on v2 todo binding: eff=%+v guard=%s binding=%s", eff, guardPolicyRaw, overwrittenBindingRaw)
	}
	// New Manager reads authoritative v2_policy (retaining exclude=["confidential"]), hides empty guard, and CAS-repairs.
	cfg6, err := store.ExternalRoutingConfiguration(ctx, []ref{todoChat6, providerRef})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(cfg6.Policies, func(p assistantwire.ExternalScopedPolicy) bool { return p.ExternalRef == todoChat6 }) {
		t.Fatalf("R5-H4 empty v2_binding_guard leaked into ExternalRoutingConfiguration.Policies: %+v", cfg6.Policies)
	}
	idx6 := slices.IndexFunc(cfg6.Bindings, func(b assistantwire.ExternalBinding) bool { return b.ID == v2Full6.ID })
	if idx6 < 0 || cfg6.Bindings[idx6].Policy.PreFilter == nil || cfg6.Bindings[idx6].Policy.PreFilter.Exclude == nil ||
		!slices.Equal(cfg6.Bindings[idx6].Policy.PreFilter.Exclude.Keywords, []string{"confidential"}) {
		t.Fatalf("R5-H4 new Manager lost exclude after legacy full-6-field write: %+v", cfg6.Bindings)
	}
	repaired := cfg6.Bindings[idx6].ExternalBindingInput
	repaired.Policy.Priority = new(99)
	if err := store.ChangeExternalBinding(ctx, cfg6.Bindings[idx6], &repaired); err != nil {
		t.Fatalf("R5-H4 ChangeExternalBinding CAS repair failed: %v", err)
	}
	var repairedRaw []byte
	if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_bindings WHERE id = $1`, v2Full6.ID).Scan(&repairedRaw); err != nil {
		t.Fatal(err)
	}
	if eff, err := resolveLegacyLayered(parentRaw, repairedRaw); err == nil {
		t.Fatalf("R5-H4 CAS repair failed to re-seal binding sentinels: eff=%+v raw=%s", eff, repairedRaw)
	}
	// Deleting the last v2 todo binding removes the hidden v2_binding_guard row and leaves capture refs empty.
	if err := store.DeleteExternalBinding(ctx, v2Full6.ID); err != nil {
		t.Fatalf("DeleteExternalBinding: %v", err)
	}
	var guardRemaining bool
	if err := database.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assistant_external_source_policies WHERE external_ref = $1)`, todoChat6).Scan(&guardRemaining); err != nil {
		t.Fatal(err)
	}
	if guardRemaining {
		t.Fatal("R5-H4 v2_binding_guard row was not cleaned up after deleting last v2 todo binding")
	}
	scopedAfterDelete, _, err := store.ExternalInboxCaptureRefs(ctx, []ref{todoChat6})
	if err != nil {
		t.Fatal(err)
	}
	if len(scopedAfterDelete) != 0 {
		t.Fatalf("R5-H4 ExternalInboxCaptureRefs non-empty after deleting last v2 todo binding: %+v", scopedAfterDelete)
	}
}

// TestSaveExternalInboxItemsDetectsReceiptConflictForLayer1PreArchive verifies R5-M6 directly
// against Postgres 16: when a legacy forward or an earlier completed/other-item receipt already
// owns (external_ref, event_id), SaveExternalInboxItems rejects a Layer-1 pre-archived row with
// *ExternalReceiptConflictError and rolls back the Inbox row write atomically, while legitimate
// fresh saves and same-(inbox_id, cursor) uncompleted retries continue succeeding.
func TestSaveExternalInboxItemsDetectsReceiptConflictForLayer1PreArchive(t *testing.T) {
	d := open(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	chat := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_r5m6_pg"}}
	evLegacyFirst := assistantwire.ExternalInboxEvent{
		Key:     "k_r5m6_legacy_first",
		Ref:     chat,
		EventID: "om_r5m6_legacy_first",
		Path:    []ref{chat, {Provider: "lark"}},
		InboxID: "ibx_r5m6_new",
		Cursor:  "om_r5m6_legacy_first",
		Title:   "Legacy won first",
	}
	// 1. Legacy forward claims (chat, om_r5m6_legacy_first) first.
	claimed, err := d.ClaimLegacyExternalInbox(ctx, []assistantwire.ExternalInboxEvent{evLegacyFirst}, "legacy:owner-1", now)
	if err != nil || !claimed {
		t.Fatalf("ClaimLegacyExternalInbox = (%v, %v), want (true, nil)", claimed, err)
	}
	preArchivedRow := db.InboxRow{
		ID:        "ibx_r5m6_new",
		Data:      []byte(`{"id":"ibx_r5m6_new","done_by":"routed","external_route":{"active":true,"rule_id":"r1"}}`),
		UpdatedAt: now,
		DoneAt:    &now,
	}
	err = d.SaveExternalInboxItems(ctx, []db.InboxRow{preArchivedRow}, []assistantwire.ExternalInboxEvent{evLegacyFirst}, now)
	var conflictErr *externalsourcestore.ExternalReceiptConflictError
	if !errors.As(err, &conflictErr) || !slices.Equal(conflictErr.InboxIDs, []string{"ibx_r5m6_new"}) {
		t.Fatalf("SaveExternalInboxItems after legacy claim = %v, want ExternalReceiptConflictError([ibx_r5m6_new])", err)
	}
	// Rolled back transaction must NOT have persisted the pre-archived DoneByRouted row.
	raw, err := d.LoadExternalInboxItem(ctx, "ibx_r5m6_new")
	if err != nil || len(raw) != 0 {
		t.Fatalf("rolled-back pre-archived Inbox row unexpectedly persisted: raw=%q err=%v", raw, err)
	}

	// 2. Fresh event saves cleanly, and same-(inbox_id, cursor) uncompleted retry also succeeds.
	evFresh := assistantwire.ExternalInboxEvent{
		Key:     "k_r5m6_fresh",
		Ref:     chat,
		EventID: "om_r5m6_fresh",
		Path:    []ref{chat, {Provider: "lark"}},
		InboxID: "ibx_r5m6_ok",
		Cursor:  "om_r5m6_fresh",
		Title:   "Fresh Layer-1 event",
	}
	rowOK := db.InboxRow{
		ID:        "ibx_r5m6_ok",
		Data:      []byte(`{"id":"ibx_r5m6_ok","done_by":"routed","external_route":{"active":true,"rule_id":"r1"}}`),
		UpdatedAt: now,
		DoneAt:    &now,
	}
	if err := d.SaveExternalInboxItems(ctx, []db.InboxRow{rowOK}, []assistantwire.ExternalInboxEvent{evFresh}, now); err != nil {
		t.Fatalf("fresh SaveExternalInboxItems failed: %v", err)
	}
	if err := d.SaveExternalInboxItems(ctx, []db.InboxRow{rowOK}, []assistantwire.ExternalInboxEvent{evFresh}, now); err != nil {
		t.Fatalf("same-(inbox_id, cursor) uncompleted retry failed: %v", err)
	}

	// 3. Replaying the same (ref, event_id) onto a DIFFERENT pre-archived Inbox row MUST conflict.
	evOtherRow := evFresh
	evOtherRow.InboxID = "ibx_r5m6_replay_other"
	rowOther := db.InboxRow{
		ID:        "ibx_r5m6_replay_other",
		Data:      []byte(`{"id":"ibx_r5m6_replay_other","done_by":"routed","external_route":{"active":true,"rule_id":"r1"}}`),
		UpdatedAt: now,
		DoneAt:    &now,
	}
	err = d.SaveExternalInboxItems(ctx, []db.InboxRow{rowOther}, []assistantwire.ExternalInboxEvent{evOtherRow}, now)
	conflictErr = nil
	if !errors.As(err, &conflictErr) || !slices.Equal(conflictErr.InboxIDs, []string{"ibx_r5m6_replay_other"}) {
		t.Fatalf("different-inbox_id replay = %v, want ExternalReceiptConflictError([ibx_r5m6_replay_other])", err)
	}

	// 4. R6-M2: Multi-event row with ONE conflicted event and ONE fresh event reports ONLY the
	// conflicted (inbox_id, event_key, event_id), rolls back the transaction cleanly, and allows
	// atomic retry with only the unconflicted event.
	evMultiConflicted := evFresh
	evMultiConflicted.Key = "k_r6m2_conflicted"
	evMultiConflicted.InboxID = "ibx_r6m2_multi"
	evMultiFresh := assistantwire.ExternalInboxEvent{
		Key:     "k_r6m2_fresh",
		Ref:     chat,
		EventID: "om_r6m2_fresh_101",
		Path:    []ref{chat, {Provider: "lark"}},
		InboxID: "ibx_r6m2_multi",
		Cursor:  evFresh.Cursor,
		Title:   "Fresh sibling comment",
	}
	rowMulti := db.InboxRow{
		ID:        "ibx_r6m2_multi",
		Data:      []byte(`{"id":"ibx_r6m2_multi","done_by":"routed","external_route":{"active":true,"rule_id":"r1","event_id":"om_r6m2_fresh_101"}}`),
		UpdatedAt: now,
		DoneAt:    &now,
	}
	err = d.SaveExternalInboxItems(ctx, []db.InboxRow{rowMulti}, []assistantwire.ExternalInboxEvent{evMultiConflicted, evMultiFresh}, now)
	conflictErr = nil
	if !errors.As(err, &conflictErr) || len(conflictErr.Conflicts) != 1 ||
		conflictErr.Conflicts[0] != (externalsourcestore.ExternalReceiptConflict{
			InboxID: "ibx_r6m2_multi", EventKey: "k_r6m2_conflicted", EventID: evMultiConflicted.EventID,
		}) {
		t.Fatalf("R6-M2 multi-event conflict = %v (conflicts=%+v), want single conflict on k_r6m2_conflicted", err, conflictErr)
	}
	if err := d.SaveExternalInboxItems(ctx, []db.InboxRow{rowMulti}, []assistantwire.ExternalInboxEvent{evMultiFresh}, now); err != nil {
		t.Fatalf("R6-M2 atomic retry with remaining unconflicted event failed: %v", err)
	}

	// 5. R7-M1: Row with ExternalEvalPending != "" (not pre-archived) also triggers
	// *ExternalReceiptConflictError when its receipt conflicts, preventing permanent stranding.
	evEvalConf := evFresh
	evEvalConf.Key = "k_r7m1_eval_conf"
	evEvalConf.InboxID = "ibx_r7m1_eval"
	rowEvalConf := db.InboxRow{
		ID:        "ibx_r7m1_eval",
		Data:      []byte(`{"id":"ibx_r7m1_eval","external_eval_pending":"om_r5m6_fresh"}`),
		UpdatedAt: now,
	}
	err = d.SaveExternalInboxItems(ctx, []db.InboxRow{rowEvalConf}, []assistantwire.ExternalInboxEvent{evEvalConf}, now)
	conflictErr = nil
	if !errors.As(err, &conflictErr) || len(conflictErr.Conflicts) != 1 || conflictErr.Conflicts[0].EventKey != "k_r7m1_eval_conf" {
		t.Fatalf("R7-M1 ExternalEvalPending conflict = %v (conflicts=%+v), want conflict on k_r7m1_eval_conf", err, conflictErr)
	}
	rawEval, err := d.LoadExternalInboxItem(ctx, "ibx_r7m1_eval")
	if err != nil || len(rawEval) != 0 {
		t.Fatalf("R7-M1 rolled-back ExternalEvalPending row unexpectedly persisted: raw=%q err=%v", rawEval, err)
	}

	// 6. R8-M1: A completed WatchOnly event on an already-delivered DoneByRouted row must NOT
	// trigger Layer-1 pre-registration conflict rollback.
	evWatchOnly := assistantwire.ExternalInboxEvent{
		Key:       "k_r8m1_watch_only",
		Ref:       chat,
		EventID:   "term:merged:r8m1",
		Path:      []ref{chat, {Provider: "lark"}},
		InboxID:   "ibx_r8m1_delivered",
		Cursor:    "om_r8m1_1",
		WatchOnly: true,
	}
	if err := d.SaveExternalInboxItems(ctx, nil, []assistantwire.ExternalInboxEvent{evWatchOnly}, now); err != nil {
		t.Fatalf("seed R8-M1 watch-only receipt failed: %v", err)
	}
	if err := d.SaveExternalInboxProgress(ctx, evWatchOnly.Key, now, nil, true); err != nil {
		t.Fatalf("complete R8-M1 watch-only receipt failed: %v", err)
	}
	rowDelivered := db.InboxRow{
		ID:        "ibx_r8m1_delivered",
		Data:      []byte(`{"id":"ibx_r8m1_delivered","done_by":"routed","external_route":{"active":false,"rule_id":"r1","delivered_op":"op_1"}}`),
		UpdatedAt: now,
		DoneAt:    &now,
	}
	if err := d.SaveExternalInboxItems(ctx, []db.InboxRow{rowDelivered}, []assistantwire.ExternalInboxEvent{evWatchOnly}, now); err != nil {
		t.Fatalf("R8-M1 completed WatchOnly on delivered routed row unexpectedly failed: %v", err)
	}
}

// TestV2BindingGuardConcurrentPolicyAndTodoBindingSerializes verifies R6-H2 against real Postgres 16:
// concurrent ChangeExternalSourcePolicy (empty -> plain v1) and BindInboxTaskTx (creating a v2 todo
// binding with exclude) on the same external_ref MUST serialize via transaction-scoped advisory locks
// so the scoped policy row NEVER loses its v2_binding_guard envelope, and mixed concurrent binding
// updates/deletes never deadlock.
func TestV2BindingGuardConcurrentPolicyAndTodoBindingSerializes(t *testing.T) {
	dsn := os.Getenv(dbtest.Env)
	if dsn == "" {
		t.Skip(dbtest.Env + " not set")
	}
	database, err := db.Open(t.Context(), dsn, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	repoStore := repositorystore.New(database)
	store := externalsourcestore.New(database)
	ctx := t.Context()

	providerRef := ref{Provider: "lark"}
	digestMode := assistantwire.ExternalForwardMode("digest")
	realtimeMode := assistantwire.ExternalForwardMode("realtime")
	askOwner := assistantwire.ExternalNewItemPolicy("ask_owner")
	ownerRole := assistantwire.ExternalActionRole("owner")
	autoRoute := assistantwire.ExternalDeliveryRoute("auto")
	digestMin := 5

	const rounds = 12
	for i := 0; i < rounds; i++ {
		chatRef := ref{Provider: "lark", Container: node{Kind: "chat", ID: assistantwire.ExternalRefID(fmt.Sprintf("oc_r6h2_conc_%d", i))}}
		todoID := fmt.Sprintf("todo_r6h2_conc_%d", i)
		createTodo(t, repoStore, todoID)

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		// Goroutine A: ChangeExternalSourcePolicy from empty inheritance to a plain v1 policy.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- store.ChangeExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
				ExternalRef: chatRef,
				Policy: assistantwire.ExternalPolicy{
					Mode:          &realtimeMode,
					NewItemPolicy: &askOwner,
				},
			}, assistantwire.ExternalPolicy{})
		}()

		// Goroutine B: BindInboxTaskTx creating a v2 todo binding with exclude=["confidential"].
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- database.Transaction(ctx, func(tx pgx.Tx) error {
				_, err := externalsourcestore.BindInboxTaskTx(ctx, tx, assistantwire.ExternalBindingInput{
					ExternalRef: chatRef,
					TargetKind:  assistantwire.ExternalTargetTodo,
					TargetID:    assistantwire.ExternalTargetID(todoID),
					Policy: assistantwire.ExternalPolicy{
						Mode:       &realtimeMode,
						ActionRole: &ownerRole,
						PreFilter: &assistantwire.ExternalPreFilter{
							Keywords: []string{"deploy"},
							Exclude:  &assistantwire.ExternalPreFilterExclude{Keywords: []string{"confidential"}},
						},
					},
				})
				return err
			})
		}()

		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("round %d concurrent write error: %v", i, err)
			}
		}

		// Invariant: regardless of A/B commit order, the scoped policy row MUST carry v2_binding_guard
		// AND the v1 override from A (realtime + ask_owner) MUST NOT be lost!
		var rawScoped []byte
		if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatRef).Scan(&rawScoped); err != nil {
			t.Fatalf("round %d missing scoped policy row: %v", i, err)
		}
		var rawMap map[string]any
		if err := json.Unmarshal(rawScoped, &rawMap); err != nil {
			t.Fatalf("round %d unmarshal scoped policy: %v", i, err)
		}
		if guarded, _ := rawMap["v2_binding_guard"].(bool); !guarded {
			t.Fatalf("round %d R6-H2 RACE: plain v1 policy overwrote v2_binding_guard! raw=%s", i, rawScoped)
		}
		cfg, err := store.ExternalRoutingConfiguration(ctx, []ref{chatRef, providerRef})
		if err != nil {
			t.Fatalf("round %d ExternalRoutingConfiguration: %v", i, err)
		}
		chatPolicyIdx := slices.IndexFunc(cfg.Policies, func(p assistantwire.ExternalScopedPolicy) bool {
			return p.ExternalRef == chatRef
		})
		if chatPolicyIdx < 0 || cfg.Policies[chatPolicyIdx].Policy.Mode == nil || *cfg.Policies[chatPolicyIdx].Policy.Mode != realtimeMode {
			t.Fatalf("round %d scoped policy lost during concurrent commit: %+v", i, cfg.Policies)
		}

		// Verify legacy 5d3d3bc full-6-field BindInboxTaskTx overwrite still fails closed against this row.
		legacyFullV1, _ := json.Marshal(map[string]any{
			"mode":                    digestMode,
			"digest_interval_minutes": digestMin,
			"delivery_route":          autoRoute,
			"action_role":             ownerRole,
			"new_item_policy":         askOwner,
			"pre_filter":              map[string]any{"keywords": []string{"deploy"}},
		})
		if err := database.Transaction(ctx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `
				UPDATE assistant_external_bindings
				SET policy = policy || $3::jsonb
				WHERE external_ref = $1 AND target_kind = 'todo' AND target_id = $2`,
				chatRef, todoID, legacyFullV1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// Any legacy v1 decoder on rawScoped MUST reject the sentinel fields on assistant_external_source_policies.
		if _, err := externalbindingadapt.Policy(assistantwire.ExternalPolicy{
			Mode: new(assistantwire.ExternalForwardMode(fmt.Sprint(rawMap["mode"]))),
		}); err == nil {
			t.Fatalf("round %d legacy v1 decoder accepted guarded scoped policy sentinel mode: raw=%s", i, rawScoped)
		}

		// Also verify DeleteExternalBinding cleanly strips the guard while preserving A's v1 policy.
		bindIdx := slices.IndexFunc(cfg.Bindings, func(b assistantwire.ExternalBinding) bool {
			return b.ExternalRef == chatRef && b.TargetID == assistantwire.ExternalTargetID(todoID)
		})
		if bindIdx < 0 {
			t.Fatalf("round %d missing todo binding for %s: %+v", i, todoID, cfg.Bindings)
		}
		if err := store.DeleteExternalBinding(ctx, cfg.Bindings[bindIdx].ID); err != nil {
			t.Fatalf("round %d DeleteExternalBinding: %v", i, err)
		}
		var rawAfterDelete []byte
		if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatRef).Scan(&rawAfterDelete); err != nil {
			t.Fatalf("round %d policy after delete: %v", i, err)
		}
		if strings.Contains(string(rawAfterDelete), "v2_binding_guard") {
			t.Fatalf("round %d v2_binding_guard not unwrapped after deleting last v2 todo binding: %s", i, rawAfterDelete)
		}
	}

	// R7-M2: Deleting a Todo directly via db.DeleteTodo (which cascades assistant_external_bindings)
	// MUST acquire the same ref advisory lock and clean up / unwrap v2_binding_guard atomically:
	//  (a) empty guard row deleted when no scoped policy existed;
	//  (b) wrapped plain v1 scoped policy unwrapped back to plain v1 JSON;
	//  (c) guard preserved while another v2 todo binding still exists on the same ref.
	t.Run("cascade_delete_todo_cleans_and_unwraps_v2_binding_guard", func(t *testing.T) {
		chatEmpty := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_r7m2_empty"}}
		createTodo(t, repoStore, "todo_r7m2_empty")
		if _, err := store.CreateExternalBinding(ctx, assistantwire.ExternalBindingInput{
			ExternalRef: chatEmpty, TargetKind: assistantwire.ExternalTargetTodo, TargetID: "todo_r7m2_empty",
			Policy: assistantwire.ExternalPolicy{
				Mode: &realtimeMode, ActionRole: &ownerRole,
				PreFilter: &assistantwire.ExternalPreFilter{
					Exclude: &assistantwire.ExternalPreFilterExclude{Keywords: []string{"secret"}},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if err := database.DeleteTodo(ctx, "todo_r7m2_empty"); err != nil {
			t.Fatalf("DeleteTodo(todo_r7m2_empty): %v", err)
		}
		var emptyGuardLeft bool
		if err := database.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assistant_external_source_policies WHERE external_ref = $1)`, chatEmpty).Scan(&emptyGuardLeft); err != nil {
			t.Fatal(err)
		}
		if emptyGuardLeft {
			t.Fatal("R7-M2 empty v2_binding_guard row left behind after DeleteTodo cascade")
		}

		chatWrapped := ref{Provider: "lark", Container: node{Kind: "chat", ID: "oc_r7m2_wrapped"}}
		if err := store.PutExternalSourcePolicy(ctx, assistantwire.ExternalScopedPolicy{
			ExternalRef: chatWrapped,
			Policy:      assistantwire.ExternalPolicy{Mode: &realtimeMode, NewItemPolicy: &askOwner},
		}); err != nil {
			t.Fatal(err)
		}
		createTodo(t, repoStore, "todo_r7m2_w1")
		createTodo(t, repoStore, "todo_r7m2_w2")
		for _, tid := range []assistantwire.ExternalTargetID{"todo_r7m2_w1", "todo_r7m2_w2"} {
			if _, err := store.CreateExternalBinding(ctx, assistantwire.ExternalBindingInput{
				ExternalRef: chatWrapped, TargetKind: assistantwire.ExternalTargetTodo, TargetID: tid,
				Policy: assistantwire.ExternalPolicy{
					Mode: &realtimeMode, ActionRole: &ownerRole, SilentRoute: assistantwire.ExternalBool(true),
				},
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Deleting w1 while w2 still exists MUST keep v2_binding_guard intact.
		if err := database.DeleteTodo(ctx, "todo_r7m2_w1"); err != nil {
			t.Fatalf("DeleteTodo(todo_r7m2_w1): %v", err)
		}
		var rawMid []byte
		if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatWrapped).Scan(&rawMid); err != nil {
			t.Fatal(err)
		}
		var midMap map[string]any
		if err := json.Unmarshal(rawMid, &midMap); err != nil {
			t.Fatal(err)
		}
		if guarded, _ := midMap["v2_binding_guard"].(bool); !guarded {
			t.Fatalf("R7-M2 prematurely stripped v2_binding_guard while second v2 todo still bound: %s", rawMid)
		}
		// Deleting the last v2 todo w2 MUST unwrap the scoped policy back to plain v1 JSON without losing Mode/NewItemPolicy.
		if err := database.DeleteTodo(ctx, "todo_r7m2_w2"); err != nil {
			t.Fatalf("DeleteTodo(todo_r7m2_w2): %v", err)
		}
		var rawFinal []byte
		if err := database.QueryRow(ctx, `SELECT policy FROM assistant_external_source_policies WHERE external_ref = $1`, chatWrapped).Scan(&rawFinal); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawFinal), "v2_binding_guard") || strings.Contains(string(rawFinal), "v2_policy") {
			t.Fatalf("R7-M2 v2_binding_guard not unwrapped after deleting last v2 todo via DeleteTodo: %s", rawFinal)
		}
		var flat assistantwire.ExternalPolicy
		if err := json.Unmarshal(rawFinal, &flat); err != nil || flat.Mode == nil || *flat.Mode != realtimeMode || flat.NewItemPolicy == nil || *flat.NewItemPolicy != askOwner {
			t.Fatalf("R7-M2 unwrapped v1 policy corrupted: err=%v flat=%+v raw=%s", err, flat, rawFinal)
		}

		// R8-M2: Concurrent DeleteTodo vs in-place v1 -> v2 policy upgrade on an existing binding
		// MUST serialize via LockExternalSourceRefsTx (zero deadlocks, zero leaked v2_binding_guard).
		for j := 0; j < 8; j++ {
			chatUp := ref{Provider: "lark", Container: node{Kind: "chat", ID: assistantwire.ExternalRefID(fmt.Sprintf("oc_r8m2_up_%d", j))}}
			tid := fmt.Sprintf("todo_r8m2_up_%d", j)
			createTodo(t, repoStore, tid)
			v1Bind, err := store.CreateExternalBinding(ctx, assistantwire.ExternalBindingInput{
				ExternalRef: chatUp, TargetKind: assistantwire.ExternalTargetTodo, TargetID: assistantwire.ExternalTargetID(tid),
				Policy: assistantwire.ExternalPolicy{Mode: &realtimeMode, ActionRole: &ownerRole},
			})
			if err != nil {
				t.Fatal(err)
			}
			goCh := make(chan struct{})
			var cwg sync.WaitGroup
			delErrCh := make(chan error, 1)
			updErrCh := make(chan error, 1)
			cwg.Add(2)
			go func() {
				defer cwg.Done()
				<-goCh
				delErrCh <- database.DeleteTodo(ctx, tid)
			}()
			go func() {
				defer cwg.Done()
				<-goCh
				if j%2 == 0 {
					_, uerr := store.UpdateExternalBinding(ctx, v1Bind.ID, assistantwire.ExternalBindingInput{
						ExternalRef: chatUp, TargetKind: assistantwire.ExternalTargetTodo, TargetID: assistantwire.ExternalTargetID(tid),
						Policy: assistantwire.ExternalPolicy{Mode: &realtimeMode, ActionRole: &ownerRole, SilentRoute: assistantwire.ExternalBool(true)},
					})
					updErrCh <- uerr
					return
				}
				// Mirror taskapp.bindRequest's exact transaction lock order (advisory -> todos FOR SHARE -> BindInboxTaskTx).
				updErrCh <- database.Transaction(ctx, func(tx pgx.Tx) error {
					if err := db.LockExternalSourceRefsTx(ctx, tx, chatUp); err != nil {
						return err
					}
					var found string
					if err := tx.QueryRow(ctx, `SELECT id FROM todos WHERE id = $1 FOR SHARE`, tid).Scan(&found); err != nil {
						if errors.Is(err, pgx.ErrNoRows) {
							return db.ErrTodoNotFound
						}
						return err
					}
					_, err := externalsourcestore.BindInboxTaskTx(ctx, tx, assistantwire.ExternalBindingInput{
						ExternalRef: chatUp, TargetKind: assistantwire.ExternalTargetTodo, TargetID: assistantwire.ExternalTargetID(tid),
						Policy: assistantwire.ExternalPolicy{Mode: &realtimeMode, ActionRole: &ownerRole, SilentRoute: assistantwire.ExternalBool(true)},
					})
					return err
				})
			}()
			close(goCh)
			cwg.Wait()
			if derr := <-delErrCh; derr != nil {
				t.Fatalf("round %d DeleteTodo concurrent with v1->v2 upgrade failed: %v", j, derr)
			}
			if uerr := <-updErrCh; uerr != nil && !errors.Is(uerr, externalsourcestore.ErrBindingNotFound) && !errors.Is(uerr, db.ErrTodoNotFound) {
				t.Fatalf("round %d UpdateExternalBinding/BindInboxTaskTx unexpected error: %v", j, uerr)
			}
			var leakedGuard bool
			if err := database.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM assistant_external_source_policies WHERE external_ref = $1)`, chatUp).Scan(&leakedGuard); err != nil {
				t.Fatal(err)
			}
			if leakedGuard {
				t.Fatalf("round %d R8-M2 RACE: v2_binding_guard leaked after DeleteTodo raced with v1->v2 upgrade!", j)
			}
		}
	})
}
