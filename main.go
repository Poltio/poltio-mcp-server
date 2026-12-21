package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/getsentry/sentry-go"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/Poltio/poltio-mcp-server/client"
	"github.com/Poltio/poltio-mcp-server/tools"
)

var version = "dev"

const destructiveWarning = "\n\n⚠️ DESTRUCTIVE: This permanently affects data in the active organization, which may be a live production organization with real content and real users. Ask the user for explicit confirmation before calling this tool, and name the active organization in that question (every tool result ends with it)."

// serverInstructions tells clients when to reach for get_docs. The get_docs
// description repeats the gist for clients that drop server instructions.
const serverInstructions = `Poltio's documentation is available through the get_docs tool. Call get_docs without arguments to see every page, then read the pages you need.

Use it to:
- suggest Poltio features that fit what the user is working on, for example while analyzing content performance or building content (lead forms, webhooks and other integrations, conversion tracking, product finders, data sources, custom domains);
- answer how-to questions about embedding widgets, the SDK, integrations and the API.

For privacy, GDPR, cookie, data-retention, hosting, security and AI-use questions, answer only from the docs (start with the "privacy" and "cookies" pages) and link the page you used. If the docs don't cover the question, say so and point the user to privacy@poltio.com instead of guessing. The Terms of Use and Privacy Policy linked from the privacy page are the binding documents.

Every Poltio tool acts in one active organization, and every tool result ends with a line naming it. It starts as the organization the user last used in the Poltio panel, which may not be the one they mean: many users, admins especially, belong to several, some of them customer accounts. Before your first create, update or delete in a conversation, tell the user which organization you will write to and wait for them to confirm it, or call switch_organization if they want another. Name the organization in every confirmation you ask for.`

// destructive appends the shared destructive-operation warning to the tool
// description and sets the MCP destructiveHint annotation. Must be listed
// after WithDescription, since it appends to the description set there.
func destructive() mcp.ToolOption {
	return func(t *mcp.Tool) {
		t.Description += destructiveWarning
		mcp.WithDestructiveHintAnnotation(true)(t)
	}
}

type orgEntry struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// errNoOrganization means the token is valid but the account cannot use the
// server yet. A sentinel so the HTTP layer can answer 403 rather than lumping
// it in with an upstream outage and inviting retries that cannot succeed.
var errNoOrganization = errors.New("this Poltio account belongs to no organization — create or join one, then reconnect")

// errNotMember means the caller asked for an organization the token's account
// does not belong to. Permanent until the caller changes the request, so 403.
var errNotMember = errors.New("this Poltio account is not a member of the requested organization")

// activateOrg selects want as the active organization, or the account's first
// one when want is empty. want is checked against the account's own list, so a
// caller cannot point a token at an organization it has no access to.
func activateOrg(c *client.PoltioClient, want string) error {
	data, err := c.GetOrganizations()
	if err != nil {
		return err
	}
	var orgs []orgEntry
	if err := json.Unmarshal(data, &orgs); err != nil {
		return fmt.Errorf("parse organizations: %w", err)
	}
	if len(orgs) == 0 {
		return errNoOrganization
	}
	if want == "" {
		c.SetOrg(strconv.Itoa(orgs[0].ID), orgs[0].Name)
		return nil
	}
	for _, o := range orgs {
		if strconv.Itoa(o.ID) == want {
			c.SetOrg(want, o.Name)
			return nil
		}
	}
	return errNotMember
}

func main() {
	token := os.Getenv("POLTIO_API_TOKEN")
	port := os.Getenv("PORT")
	if port == "" && token == "" {
		log.Fatal("POLTIO_API_TOKEN environment variable is required")
	}

	c := client.New(token)
	baseClient = c

	if token != "" {
		// Never exit here. A stdio client such as Claude Desktop reports a startup
		// exit as "write EPIPE / Server disconnected" and discards this log, so the
		// user is told nothing. Starting anyway lets the first tool call return the
		// real reason — see client.ErrUnauthorized.
		if err := activateOrg(c, ""); err != nil {
			log.Printf("warning: no active organization selected: %v", err)
		}
	}

	// Identity a client can show next to the connector. The icon is served by
	// this server itself (see iconPath), so the URL is only reachable in HTTP
	// mode — harmless in stdio mode, where no client fetches it.
	s := server.NewMCPServer("poltio", version,
		server.WithTitle("Poltio"),
		server.WithWebsiteURL("https://poltio.com"),
		server.WithIcons(mcp.Icon{Src: iconURL(), MIMEType: "image/png", Sizes: []string{"1040x1040"}}),
		server.WithToolHandlerMiddleware(reportPanics),
		server.WithInstructions(serverInstructions),
	)

	// ── Content ──────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_content",
		mcp.WithDescription("List Poltio content (polls, quizzes, tests) with optional pagination and filtering."),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page (default: 12)")),
		mcp.WithString("type", mcp.Description("Filter by type: poll, set, test, quiz, this-that, would-you-rather")),
		mcp.WithString("q", mcp.Description("Search query against title and description")),
		mcp.WithString("order", mcp.Description("Sort field: created_at (default), updated_at, vote_count, voter_count, type, id, end_date")),
		mcp.WithString("sort", mcp.Description("Sort direction: desc (default) or asc")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListContent))

	s.AddTool(mcp.NewTool(
		"get_content",
		mcp.WithDescription("Get a single Poltio content item with its metrics."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContent))

	s.AddTool(mcp.NewTool(
		"create_content",
		mcp.WithDescription(`Create a new Poltio content item. It starts as a draft — call publish_content to make it live.

A Poltio content item is an interactive widget made of a cover screen, one or more questions (each with answers), and result screens.

IMPORTANT: Every content type requires at least one result screen (add a default result with is_default=1). Without a result screen, users see nothing after answering the last question.

Pick the type that matches the experience:
- poll: a standalone voting poll that shows live vote percentages and counts.
- set: a multi-question flow. This single API type backs three dashboard presets: "Survey" (a plain set, no result logic), "Calculator"/Product Finder (set with is_calculator=1 — the result is chosen by a math formula over per-answer calculator values), and "Searchable" Product Finder (set with is_searchable=1 — results are matched by search query/filters set on the answers).
- quiz: a right/wrong quiz. Mark one correct answer per question and set attributes_json gives_feedback=1 and show_correct_answer=1 (the panel's quiz preset turns both on); optionally show a timer (show_timer) and the score (display_results).
- test: a personality/outcome test. Answers carry points (set_answer_result_point) that add up to a matching result screen chosen by its min_c–max_c score range.
- this-that: a single "This or That" question. Only one question is allowed and the answer count should be a power of 2 (2, 4, 8, ...).
- would-you-rather: a single "Would You Rather" question, the dilemma variant of this-that; also single-question, and right/wrong feedback (attributes_json gives_feedback=1) is on by default in the dashboard preset.

After creating, use add_question / add_answer / add_result to build it out. Workflow: create_content → add_question(s) → add_answer(s) → add_result(s) (always add at least one default result) → publish_content.

Public contents are accessible via https://www.poltio.com/widget/{public_id} — generate the link with this formula when the user asks to see their public content.`),
		mcp.WithString("type", mcp.Description("Content type. API values: poll, set, test, quiz, this-that, would-you-rather. Note: 'set' backs three dashboard presets — Survey (plain set), Calculator/Product Finder (set + is_calculator), and Searchable Product Finder (set + is_searchable)."), mcp.Required()),
		mcp.WithString("title", mcp.Description("End-user facing title"), mcp.Required()),
		mcp.WithString("desc", mcp.Description("Cover screen description (optional)")),
		mcp.WithString("name", mcp.Description("Internal non-public name (optional)")),
		mcp.WithString("background", mcp.Description("Cover image path returned by upload_image (optional)")),
		mcp.WithString("alt", mcp.Description("Alt text for the cover image")),
		mcp.WithString("vertical_image", mcp.Description("Wide screen layout cover image path")),
		mcp.WithString("vertical_mobile_image", mcp.Description("Main cover image for single-column mobile view")),
		mcp.WithString("embed_footer_url", mcp.Description("URL for the footer image")),
		mcp.WithString("theme_id", mcp.Description("Theme ID to style the widget with (from list_themes)")),
		mcp.WithString("session_rate_limit", mcp.Description("How aggressively repeat sessions from the same visitor are throttled: none, moderate or strict.")),
		mcp.WithNumber("skip_start", mcp.Description("Skip cover card and start from first question: 0 (default) or 1")),
		mcp.WithNumber("skip_result", mcp.Description("Skip result card: 0 (default) or 1")),
		mcp.WithNumber("hide_results", mcp.Description("Hide vote percentages: 0 (default) or 1")),
		mcp.WithNumber("hide_counter", mcp.Description("Hide vote counter: 0 (default) or 1")),
		mcp.WithNumber("display_repeat", mcp.Description("Show play again button: 0 (default) or 1")),
		mcp.WithNumber("is_searchable", mcp.Description("Turns a 'set' into a Searchable Product Finder: results are matched from the answers' search_query/search_filter instead of fixed score ranges. 0 (default) or 1.")),
		mcp.WithNumber("is_calculator", mcp.Description("Turns a 'set' into a Calculator/Product Finder: the result is computed from attributes_json cal_formula over per-answer calculator values. 0 (default) or 1.")),
		mcp.WithNumber("search_results_per_page", mcp.Description("Max number of results shown to the user for searchable content. Range 1-10 (default: 5; recommended 3-5).")),
		mcp.WithNumber("boost_results_min_view", mcp.Description("Searchable result boosting: minimum view count a result needs before its performance affects ranking")),
		mcp.WithNumber("boost_results_ratio", mcp.Description("Searchable result boosting: how strongly result performance affects ranking, 0-100")),
		mcp.WithNumber("result_loading", mcp.Description("Display a loading screen between the last question and the result: 0 or 1. Defaults to 1 for a test, a Calculator (set with is_calculator=1) and a Searchable Product Finder (set with is_searchable=1), as the panel does, and to 0 otherwise.")),
		mcp.WithString("loading_next_question_label", mcp.Description("Custom loading label between questions")),
		mcp.WithString("loading_result_label", mcp.Description("Custom loading label between last question and result")),
		mcp.WithNumber("play_once", mcp.Description("Restrict the content to one session per user (tracked by uuid / Poltio session id): 0 (default) or 1")),
		mcp.WithString("play_once_strategy", mcp.Description("When a user counts as having played: 'start' (counted as soon as they begin) or 'result' (counted only once they reach the result screen). Default: result.")),
		mcp.WithString("play_once_msg", mcp.Description("Custom message for play-once error screen")),
		mcp.WithString("play_once_img", mcp.Description("Custom image for play-once error screen")),
		mcp.WithString("play_once_link", mcp.Description("Custom button link for play-once error screen")),
		mcp.WithString("play_once_btn", mcp.Description("Custom button text for play-once error screen")),
		mcp.WithNumber("end_date_day", mcp.Description("Auto-finish content after this many days")),
		mcp.WithNumber("end_date_hour", mcp.Description("Auto-finish content after this many hours")),
		mcp.WithNumber("end_date_minute", mcp.Description("Auto-finish content after this many minutes")),
		mcp.WithString("attributes_json", mcp.Description(`Advanced/behavioral settings as a JSON object. Fields:
- cal_formula (string): formula used to compute the result for calculator contents (is_calculator=1), evaluated over the per-answer/per-question calculator values.
- gives_feedback (0/1): the panel's "Show Wrong Answer" — after a vote, mark the voter's answer red if wrong and green if right; required for quiz scoring.
- show_correct_answer (0/1): the panel's "Show Correct Answer" — after a vote, highlight the correct answer in green, also when the voter picked a wrong one. Defaults to the gives_feedback value when never set.
- show_timer (0/1): show a running session timer on the widget, for timed competitions/quizzes.
- display_results (0/1, default 1): show the user's correct-answer count on the result screen (requires gives_feedback=1).
- pool_question_count (int): show only this many questions, chosen at random per user, out of all questions added.
- time_limit (int, minutes): countdown timer; the session jumps to the result screen when it reaches 0.
- recom_title (string): heading shown above the results when more than one result is returned, e.g. "Our Recommendations".
- noindex (0/1): ask search engines not to index the hosted widget page directly (does not affect the page you embed it in).
- canonical (string URL): add a canonical rel tag to the widget page.
- redirect (string URL): redirect the widget page to this URL.
- keywords (string): meta keywords for the widget page.`)),
		mcp.WithString("options_json", mcp.Description(`Display options as a JSON object. Fields:
- design (string): widget design — "2026-01" (the current vertical-image design, enabling the options below), "chatbot" (the content plays as a chat conversation; typically shown through a widget whose trigger-type is "chatbot"), or "" (empty, the legacy 2025 design). Defaults to "2026-01", as the panel's editor does for new content; pass "" only to deliberately create content on the legacy design.
- chat_name (string): the bot's display name in the chat header ("chatbot" design only).
- chat_avatar (string): the bot's avatar — an image filename returned by upload_image ("chatbot" design only).
- result_background_blur ("on"/"off"): blur the background image behind result cards (2026 design only).
- share ("off"/""): set "off" to hide the share button (2026 design only).
- list_bullet_points ("true"/""): render result descriptions as bullet points (searchable content, 2026 design only).
- bundle_title (string): heading above bundled/companion results, e.g. "Pairs perfectly with".
- result_button_placement ("top"/"bottom"): where the result CTA button is placed.
- hide_result_session_id (0/1): hide the session ID line on the result screen.
- store_visitor_ip (boolean, default true): when true, visitor IP addresses are kept for 30 days, then deleted; false never stores them for this content. Location reports keep working either way.`)),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateContent))

	s.AddTool(mcp.NewTool(
		"publish_content",
		mcp.WithDescription("Publish a draft Poltio content item, making it publicly accessible at https://www.poltio.com/widget/{public_id}."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
	), withAuth(tools.PublishContent))

	s.AddTool(mcp.NewTool(
		"list_drafts",
		mcp.WithDescription("List unpublished (draft) Poltio content items."),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page (default: 12)")),
		mcp.WithString("type", mcp.Description("Filter by type: poll, set, test, quiz, this-that, would-you-rather")),
		mcp.WithString("q", mcp.Description("Search query against title and description")),
		mcp.WithString("order", mcp.Description("Sort field: created_at (default), updated_at, vote_count, voter_count, type, id, end_date")),
		mcp.WithString("sort", mcp.Description("Sort direction: desc (default) or asc")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListDrafts))

	s.AddTool(mcp.NewTool(
		"update_content",
		mcp.WithDescription("Update an existing Poltio content item's metadata, cover images, and behavioral options. Only the fields you pass are changed. The API validates title and type on every update, so this tool reads the stored content and sends the current values back when you omit them. See create_content for the meaning of each content type and option."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("title", mcp.Description("New end-user facing title. Left as-is when omitted.")),
		mcp.WithString("desc", mcp.Description("New cover screen description")),
		mcp.WithString("name", mcp.Description("New internal non-public name")),
		mcp.WithString("type", mcp.Description("Content type. API values: poll, set, test, quiz, this-that, would-you-rather. 'set' backs the Survey, Calculator/Product Finder (is_calculator) and Searchable Product Finder (is_searchable) presets. Required by the API on every update — pass the current type back unless you mean to convert the content.")),
		mcp.WithString("background", mcp.Description("Cover image path returned by upload_image")),
		mcp.WithString("alt", mcp.Description("Alt text for the cover image")),
		mcp.WithString("vertical_image", mcp.Description("Wide screen layout cover image path")),
		mcp.WithString("vertical_mobile_image", mcp.Description("Main cover image for single-column mobile view")),
		mcp.WithString("embed_footer_url", mcp.Description("URL for the footer image")),
		mcp.WithString("theme_id", mcp.Description("Theme ID to style the widget with (from list_themes)")),
		mcp.WithString("session_rate_limit", mcp.Description("How aggressively repeat sessions from the same visitor are throttled: none, moderate or strict.")),
		mcp.WithNumber("skip_start", mcp.Description("Skip cover card: 0 or 1")),
		mcp.WithNumber("skip_result", mcp.Description("Skip result card: 0 or 1")),
		mcp.WithNumber("hide_results", mcp.Description("Hide vote percentages: 0 or 1")),
		mcp.WithNumber("hide_counter", mcp.Description("Hide vote counter: 0 or 1")),
		mcp.WithNumber("display_repeat", mcp.Description("Show play again button: 0 or 1")),
		mcp.WithNumber("is_searchable", mcp.Description("Searchable Product Finder: match results from the answers' search_query/search_filter. 0 or 1.")),
		mcp.WithNumber("is_calculator", mcp.Description("Calculator/Product Finder: compute the result from attributes_json cal_formula over per-answer calculator values. 0 or 1.")),
		mcp.WithNumber("search_results_per_page", mcp.Description("Max results shown for searchable content. Range 1-10 (recommended 3-5).")),
		mcp.WithNumber("boost_results_min_view", mcp.Description("Searchable result boosting: minimum view count a result needs before its performance affects ranking")),
		mcp.WithNumber("boost_results_ratio", mcp.Description("Searchable result boosting: how strongly result performance affects ranking, 0-100")),
		mcp.WithNumber("result_loading", mcp.Description("Display loading screen before result: 0 or 1. The panel turns it on when is_calculator or is_searchable is switched on; pass result_loading=1 alongside to do the same.")),
		mcp.WithString("loading_next_question_label", mcp.Description("Custom loading label between questions")),
		mcp.WithString("loading_result_label", mcp.Description("Custom loading label before result")),
		mcp.WithNumber("play_once", mcp.Description("Restrict to one session per user (tracked by uuid / Poltio session id): 0 or 1")),
		mcp.WithString("play_once_strategy", mcp.Description("When a user counts as played: 'start' (on begin) or 'result' (on reaching the result screen)")),
		mcp.WithString("play_once_msg", mcp.Description("Custom play-once message")),
		mcp.WithString("play_once_img", mcp.Description("Custom play-once image path")),
		mcp.WithString("play_once_link", mcp.Description("Custom play-once button link")),
		mcp.WithString("play_once_btn", mcp.Description("Custom play-once button text")),
		mcp.WithNumber("end_date_day", mcp.Description("Auto-finish after this many days")),
		mcp.WithNumber("end_date_hour", mcp.Description("Auto-finish after this many hours")),
		mcp.WithNumber("end_date_minute", mcp.Description("Auto-finish after this many minutes")),
		mcp.WithString("attributes_json", mcp.Description(`Advanced/behavioral settings as a JSON object. Fields:
- cal_formula (string): formula used to compute the result for calculator contents (is_calculator=1), evaluated over the per-answer/per-question calculator values.
- gives_feedback (0/1): the panel's "Show Wrong Answer" — after a vote, mark the voter's answer red if wrong and green if right; required for quiz scoring.
- show_correct_answer (0/1): the panel's "Show Correct Answer" — after a vote, highlight the correct answer in green, also when the voter picked a wrong one. Defaults to the gives_feedback value when never set.
- show_timer (0/1): show a running session timer on the widget, for timed competitions/quizzes.
- display_results (0/1, default 1): show the user's correct-answer count on the result screen (requires gives_feedback=1).
- pool_question_count (int): show only this many questions, chosen at random per user, out of all questions added.
- time_limit (int, minutes): countdown timer; the session jumps to the result screen when it reaches 0.
- recom_title (string): heading shown above the results when more than one result is returned, e.g. "Our Recommendations".
- noindex (0/1): ask search engines not to index the hosted widget page directly (does not affect the page you embed it in).
- canonical (string URL): add a canonical rel tag to the widget page; null removes it.
- redirect (string URL): redirect the widget page to this URL; null removes it.
- keywords (string): meta keywords for the widget page.`)),
		mcp.WithString("options_json", mcp.Description(`Display options as a JSON object, merged into the stored ones — send only the options you change; the rest are kept. See create_content options_json for the field list (design, result_background_blur, share, list_bullet_points, bundle_title, result_button_placement, hide_result_session_id, store_visitor_ip). Unlike create_content this applies no design default: existing content keeps the design it has unless you set one.`)),
	), withAuth(tools.UpdateContent))

	s.AddTool(mcp.NewTool(
		"delete_content",
		mcp.WithDescription("Permanently delete a Poltio content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteContent))

	s.AddTool(mcp.NewTool(
		"duplicate_content",
		mcp.WithDescription("Duplicate an existing Poltio content item into a new draft."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.DuplicateContent))

	s.AddTool(mcp.NewTool(
		"get_content_edit",
		mcp.WithDescription("Get full editable content object including all questions, answers, results, and conditions."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentEdit))

	s.AddTool(mcp.NewTool(
		"list_templates",
		mcp.WithDescription("List available Poltio content templates."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListTemplates))

	s.AddTool(mcp.NewTool(
		"get_template",
		mcp.WithDescription("Get a single content template with all its data."),
		mcp.WithString("public_id", mcp.Description("Template public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetTemplate))

	s.AddTool(mcp.NewTool(
		"use_template",
		mcp.WithDescription("Clone a content template into a new draft content item in your account."),
		mcp.WithString("public_id", mcp.Description("Template public identifier"), mcp.Required()),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.UseTemplate))

	s.AddTool(mcp.NewTool(
		"get_content_results",
		mcp.WithDescription("Get paginated vote results for a content item (per-answer vote counts and stats)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page, 1-100 (default: 12)")),
		mcp.WithString("order_by", mcp.Description("Sort field: position (default), id, click_count, counter")),
		mcp.WithString("order_dir", mcp.Description("Sort direction: desc (default) or asc")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentResults))

	s.AddTool(mcp.NewTool(
		"get_content_sessions",
		mcp.WithDescription("Get paginated user sessions for a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page (default: 50)")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentSessions))

	s.AddTool(mcp.NewTool(
		"sync_content_sessions",
		mcp.WithDescription("Export a content item's sessions for syncing into your own systems: cursor-paginated, one row per session with its votes, results shown, result clicks and conversions. Use updated_after (or a cursor) to fetch only what changed since your last sync; get_content_sessions is the lighter page-numbered view for browsing."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("cursor", mcp.Description("Cursor from the previous response's next_cursor, to fetch the following page")),
		mcp.WithNumber("per_page", mcp.Description("Sessions per page, 1-500 (default: 100)")),
		mcp.WithString("start", mcp.Description("Only sessions created on or after this date (YYYY-MM-DD), at most 3 years back")),
		mcp.WithString("end", mcp.Description("Only sessions created on or before this date (YYYY-MM-DD), not in the future")),
		mcp.WithString("updated_after", mcp.Description("Only sessions changed since this timestamp (YYYY-MM-DD HH:MM:SS) — the incremental sync filter")),
		mcp.WithNumber("completed_only", mcp.Description("Only sessions that reached the result screen: 0 (default) or 1")),
		mcp.WithNumber("include_votes", mcp.Description("Include each session's individual votes: 0 (default) or 1")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.SyncContentSessions))

	s.AddTool(mcp.NewTool(
		"get_content_result_metrics",
		mcp.WithDescription("Per-result performance for a content item: view count, click count and click-through rate for each result screen, over an optional date range. Use it to see which results are shown and clicked most; get_content_results lists the result screens themselves."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page, 1-500 (default: 50)")),
		mcp.WithString("start", mcp.Description("Count views and clicks from this date (YYYY-MM-DD), at most 3 years back")),
		mcp.WithString("end", mcp.Description("Count views and clicks up to this date (YYYY-MM-DD), not in the future")),
		mcp.WithNumber("with_trashed", mcp.Description("Include deleted result screens: 0 (default) or 1")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentResultMetrics))

	s.AddTool(mcp.NewTool(
		"get_content_metrics",
		mcp.WithDescription("Get time-series metrics for a content item grouped by period."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("period", mcp.Description("Grouping period: day, week, month, year"), mcp.Required()),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithString("metrics", mcp.Description("Comma-separated metric names (defaults to all): view, vote, voter, start, finish, undo, result_view, result_view_unique, result_click, result_click_unique, result_swipe, result_click_secondary, result_click_compare, result_click_compare_submit, result_click_compare_pdp, conversion, result_click_start_over, result_click_share, result_click_bundle")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentMetrics))

	s.AddTool(mcp.NewTool(
		"get_content_stats",
		mcp.WithDescription("Get aggregate stat totals for a single content item (views, votes, voters, starts, finishes, result clicks, conversion, ...) for a date range. This is the summary shown at the top of the content's stats page; use get_content_metrics for time series."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentStats))

	s.AddTool(mcp.NewTool(
		"get_vote_sources",
		mcp.WithDescription("Get paginated vote sources for a content item: one row per referring URL with its vote count (vote-level granularity; see get_session_urls for session-level counts)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetVoteSources))

	s.AddTool(mcp.NewTool(
		"get_sankey",
		mcp.WithDescription("Get Sankey diagram data showing user flow through a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSankey))

	s.AddTool(mcp.NewTool(
		"get_sankey_users",
		mcp.WithDescription("Get users who took a specific path in the Sankey diagram."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("from_id", mcp.Description("Source node ID"), mcp.Required()),
		mcp.WithString("to_id", mcp.Description("Target node ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSankeyUsers))

	s.AddTool(mcp.NewTool(
		"get_searchable_fields",
		mcp.WithDescription("Get all searchable and filterable fields defined for a searchable content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSearchableFields))

	s.AddTool(mcp.NewTool(
		"get_session_urls",
		mcp.WithDescription("Get session URLs grouped by URL with session counts for a content item. This powers the dashboard's 'Vote Sources' report — where sessions came from, one row per URL."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSessionUrls))

	// ── Content shares ────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_content_shares",
		mcp.WithDescription("List the share secrets issued for a content item. A share lets someone outside the organization read that content's stats and results without a Poltio account. Each row shows who created it, when it expires and whether it has been revoked — but never the secret itself."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListContentShares))

	s.AddTool(mcp.NewTool(
		"create_content_share",
		mcp.WithDescription("Issue a share secret for a content item, giving read-only access to its stats and results to anyone holding the secret. The response carries secret_key — the only time it is ever shown, since it is stored hashed. Treat it as a credential: hand it to the user, and do not put it anywhere it would be retained."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Name for this share, e.g. who or what it is for"), mcp.Required()),
		mcp.WithString("time_frame", mcp.Description("How long the share stays valid: '1 day', '7 days' (default) or '15 days'")),
	), withAuth(tools.CreateContentShare))

	s.AddTool(mcp.NewTool(
		"revoke_content_share",
		mcp.WithDescription("Revoke a share secret. Anyone still holding it loses access immediately, and it cannot be un-revoked — issue a new share instead."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("share_id", mcp.Description("Share ID from list_content_shares"), mcp.Required()),
		destructive(),
	), withAuth(tools.RevokeContentShare))

	// ── Image Upload ──────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"upload_image",
		mcp.WithDescription("Upload an image to Poltio. Returns a file path to use as the background field in content, questions, answers, or results. Provide the image with EXACTLY ONE of image_path, image_url, or image_base64. PREFER image_path or image_url: the server reads the bytes itself, so the image never passes through the conversation — base64 is slow and fails for larger images because the whole payload has to be generated as the tool argument. Images must not exceed 2 MiB and be one of the supported formats: png, jpg, jpeg, gif, webp. IMPORTANT: when creating images for quiz or test questions, the image must be thematic only — it must NOT contain text or visuals that reveal or hint at the correct answer."),
		mcp.WithString("image_path", mcp.Description("Preferred. Local filesystem path to the image file; the server reads it directly. Use this whenever the image exists on disk where the server runs (e.g. a saved or generated file).")),
		mcp.WithString("image_url", mcp.Description("An http(s) URL to the image; the server fetches it directly. Use this for remotely hosted images instead of downloading and re-encoding them.")),
		mcp.WithString("image_base64", mcp.Description("Fallback for when you only have raw bytes. Base64-encoded image data, either a raw base64 string or a data URI such as data:image/png;base64,.... The decoded image must not exceed 2 MiB. Avoid for large images — the entire payload must be emitted as the tool argument, which is slow and can fail.")),
		mcp.WithString("ext", mcp.Description("Optional file extension without the dot: png, jpg, jpeg, gif, webp. If omitted, it is derived from the image content.")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.UploadImage))

	// ── Questions ─────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"add_question",
		mcp.WithDescription(`Add a new question to a content item. answer_type determines how the user responds:
- media / text: a normal single- or multiple-choice question. Use 'media' when the answers have images, 'text' for text-only answers (same family). Combine with allow_multiple_answers for multi-select.
- score: a fixed numeric scale (e.g. 1–5) where each option carries a value; used in scored quizzes/tests and calculators.
- star_rating: a star-based rating input.
- free_text: a free-form text box the user types into (no preset answers; read submissions later with get_question_inputs).
- free_number: a free-form numeric input.
- autocomplete: a typed input that suggests from your predefined answers as the user types; best when you have roughly 15–1000 answers (tune how many suggestions show with recommended_popular_answer).
- slider: a numeric slider. Its answers are the slider stops: add one answer per value, ascending, with add_answers_bulk (e.g. 0,10,20…100 — at most 100 stops, the last one being the maximum), and label the two ends with options_json.
- wheel: a spin-the-wheel presentation of ordinary answers — each answer is a slice.
- mystery-box: ordinary answers presented as boxes the user reveals; add answers exactly as for text/media.
- scratch-card: accepted by the API but not offered by the dashboard editor, so how it renders in the widget is unverified — prefer mystery-box unless the user asks for it by name.
'yesno' and 'refer' are legacy types still found on older content but no longer settable — the API rejects them, so such a question cannot be updated through update_question either.
After adding the question, attach answers with add_answer or add_answers_bulk (free_text/free_number questions take no answers).`),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("title", mcp.Description("Question text shown to the user"), mcp.Required()),
		mcp.WithString("answer_type", mcp.Description("How the user answers: media or text (single/multi choice — media if answers have images), score (numeric scale), star_rating (stars), free_text (typed text), free_number (typed number), autocomplete (typed input with answer suggestions, for ~15–1000 answers), slider (numeric slider whose answers are its stops), wheel (spin wheel), mystery-box (boxes the user reveals), scratch-card (accepted by the API, unverified in the widget)"), mcp.Required()),
		mcp.WithString("background", mcp.Description("Question image path returned by upload_image. For quiz/test content, the image must be thematic only — it must NOT contain text or visuals that reveal or hint at the correct answer.")),
		mcp.WithString("alt", mcp.Description("Alt text for the question image")),
		mcp.WithString("vertical_image", mcp.Description("Wide screen layout question image path")),
		mcp.WithString("vertical_mobile_image", mcp.Description("Question image for single-column mobile view")),
		mcp.WithString("desc", mcp.Description("Question description shown under the title")),
		mcp.WithNumber("allow_multiple_answers", mcp.Description("Let users pick more than one answer (multi-select / multi-punch): 0 (default) or 1. Pair with max_multi_punch_answer to cap selections.")),
		mcp.WithNumber("is_skippable", mcp.Description("Let users move to the next question without answering: 0 (default) or 1")),
		mcp.WithNumber("rotate_answers", mcp.Description("Shuffle the answer order independently for each user: 0 (default) or 1. Note: passing 1 for quiz and test content ensures each user sees answers in a different order.")),
		mcp.WithNumber("rotate_answers_last", mcp.Description("Shuffle the answers but keep the last N in place (e.g. 1 keeps 'None of the above' at the bottom). 0 (default) keeps none fixed. Any N > 0 shuffles on its own, without rotate_answers.")),
		mcp.WithString("name", mcp.Description("Question name, only for internal use")),
		mcp.WithNumber("max_multi_punch_answer", mcp.Description("Maximum number of answers a user may select. Only meaningful when allow_multiple_answers=1.")),
		mcp.WithNumber("recommended_popular_answer", mcp.Description("For autocomplete questions: how many of the most-voted answers to suggest as the user types.")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result URL for this question's selection, used to pass data to downstream lead/redirect URLs.")),
		mcp.WithNumber("is_searchable", mcp.Description("Mark this question's votes as usable in search queries/filters for Searchable Product Finders: 0 (default) or 1.")),
		mcp.WithString("cal_val_default", mcp.Description("Calculator contents only: default calculator value applied to every answer in this question that has no value of its own.")),
		mcp.WithString("autocomplete_help", mcp.Description("Custom helper text shown under an autocomplete input.")),
		mcp.WithString("autocomplete_placeholder", mcp.Description("Custom placeholder text for the autocomplete input field.")),
		mcp.WithNumber("position", mcp.Description("Numeric position (order) of this question within the content. Lower shows first.")),
		mcp.WithString("conditions", mcp.Description("Comma-separated Answer IDs (from earlier questions); this question is only shown to users who selected one of them. See condition_reverse to invert.")),
		mcp.WithNumber("condition_reverse", mcp.Description("Invert the display conditions: 0 = show only to users who selected the condition answer(s); 1 = show only to users who did NOT select them.")),
		mcp.WithString("options_json", mcp.Description(`Per-question options as a JSON object, replacing the stored one wholesale. Only the slider end labels are supported: {"min_label": "Not at all", "max_label": "Very much"}.`)),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddQuestion))

	s.AddTool(mcp.NewTool(
		"update_question",
		mcp.WithDescription("Update an existing question. See add_question for the meaning of each answer_type. Only the fields you pass are changed, but the API validates title and answer_type on every update — pass the current values back (read them with get_content_edit) when you are changing something else. A position or conditions change that would put a conditioned question above the question its condition depends on is rejected with a 400."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithString("title", mcp.Description("Question text shown to the user. Required by the API on every update, even when unchanged."), mcp.Required()),
		mcp.WithString("answer_type", mcp.Description("How the user answers: media or text (single/multi choice — media if answers have images), score (numeric scale), star_rating (stars), free_text (typed text), free_number (typed number), autocomplete (typed input with answer suggestions, for ~15–1000 answers), slider (numeric slider whose answers are its stops), wheel (spin wheel), mystery-box (boxes the user reveals), scratch-card (accepted by the API, unverified in the widget)"), mcp.Required()),
		mcp.WithString("background", mcp.Description("Question image path returned by upload_image. For quiz/test content, the image must be thematic only — it must NOT contain text or visuals that reveal or hint at the correct answer.")),
		mcp.WithString("alt", mcp.Description("Alt text for the question image")),
		mcp.WithString("vertical_image", mcp.Description("Wide screen layout question image path")),
		mcp.WithString("vertical_mobile_image", mcp.Description("Question image for single-column mobile view")),
		mcp.WithString("desc", mcp.Description("Question description shown under the title")),
		mcp.WithNumber("allow_multiple_answers", mcp.Description("Let users pick more than one answer (multi-select / multi-punch): 0 or 1. Pair with max_multi_punch_answer to cap selections.")),
		mcp.WithNumber("is_skippable", mcp.Description("Let users move to the next question without answering: 0 or 1")),
		mcp.WithNumber("rotate_answers", mcp.Description("Shuffle the answer order independently for each user: 0 or 1. Always pass 1 for quiz and test content so answer order varies per user.")),
		mcp.WithNumber("rotate_answers_last", mcp.Description("Shuffle the answers but keep the last N in place (e.g. 1 keeps 'None of the above' at the bottom). 0 keeps none fixed. Any N > 0 shuffles on its own, without rotate_answers.")),
		mcp.WithString("name", mcp.Description("Question name, only for internal use")),
		mcp.WithNumber("max_multi_punch_answer", mcp.Description("Maximum number of answers a user may select. Only meaningful when allow_multiple_answers=1.")),
		mcp.WithNumber("recommended_popular_answer", mcp.Description("For autocomplete questions: how many of the most-voted answers to suggest as the user types.")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result URL for this question's selection, used to pass data to downstream lead/redirect URLs.")),
		mcp.WithNumber("is_searchable", mcp.Description("Mark this question's votes as usable in search queries/filters for Searchable Product Finders: 0 (default) or 1.")),
		mcp.WithString("cal_val_default", mcp.Description("Calculator contents only: default calculator value applied to every answer in this question that has no value of its own.")),
		mcp.WithString("autocomplete_help", mcp.Description("Custom helper text shown under an autocomplete input.")),
		mcp.WithString("autocomplete_placeholder", mcp.Description("Custom placeholder text for the autocomplete input field.")),
		mcp.WithNumber("position", mcp.Description("Numeric position (order) of this question within the content. Lower shows first.")),
		mcp.WithString("conditions", mcp.Description("Comma-separated Answer IDs (from earlier questions); this question is only shown to users who selected one of them. See condition_reverse to invert.")),
		mcp.WithNumber("condition_reverse", mcp.Description("Invert the display conditions: 0 = show only to users who selected the condition answer(s); 1 = show only to users who did NOT select them.")),
		mcp.WithString("options_json", mcp.Description(`Per-question options as a JSON object, replacing the stored one wholesale. Only the slider end labels are supported: {"min_label": "Not at all", "max_label": "Very much"}.`)),
	), withAuth(tools.UpdateQuestion))

	s.AddTool(mcp.NewTool(
		"delete_question",
		mcp.WithDescription("Delete a question from a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteQuestion))

	// ── Answers ───────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"add_answer",
		mcp.WithDescription("Add a single answer to a question. Use background to set an image answer (upload_image first)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithString("title", mcp.Description("Answer text (optional when background image is provided)")),
		mcp.WithString("background", mcp.Description("Answer image path returned by upload_image")),
		mcp.WithString("alt", mcp.Description("Alt text for the answer image")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result URL after a user picks this answer, e.g. '&color=blue'. Carries the selection into downstream lead/redirect URLs.")),
		mcp.WithNumber("has_right_answer", mcp.Description("Enable right/wrong scoring for this answer (works with content attributes_json gives_feedback): 0 (default) or 1")),
		mcp.WithNumber("is_right_answer", mcp.Description("Mark this as the correct answer for a quiz question: 0 (default) or 1")),
		mcp.WithNumber("is_mutually_exclusive", mcp.Description("In a multi-select question, selecting this answer deselects all others (e.g. a 'None of the above' option): 0 (default) or 1")),
		mcp.WithString("cal_val", mcp.Description("Calculator contents only: this answer's calculator value, used by the content's cal_formula. Overrides the question's cal_val_default.")),
		mcp.WithString("search_query", mcp.Description("Searchable Product Finder only: search-index query run to fetch matching results when this answer is selected.")),
		mcp.WithString("search_filter", mcp.Description("Searchable Product Finder only: search-index filter applied when this answer is selected, e.g. 'color: [blue]'. At most 16383 characters.")),
		mcp.WithNumber("position", mcp.Description("Numeric position (order) of this answer within the question. Lower shows first.")),
		mcp.WithNumber("max_vote", mcp.Description("Cap this answer at this many votes; once reached it is disabled and disabled_msg is shown. 0 = unlimited.")),
		mcp.WithString("addon", mcp.Description("Extra metadata attached to this answer; forwarded to GTM events, Pixel events, webhooks and leads when the answer is selected.")),
		mcp.WithString("disabled_msg", mcp.Description("Message shown in place of this answer once it is disabled (e.g. after hitting max_vote).")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddAnswer))

	s.AddTool(mcp.NewTool(
		"add_answers_bulk",
		mcp.WithDescription("Add several text answers to a question at once — the fast way to populate a single/multiple-choice question. Each line becomes its own answer. For images, points, leads or per-answer settings, use add_answer instead."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithString("answers", mcp.Description("Answer texts, one per line. Each non-empty line becomes a separate answer."), mcp.Required()),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddAnswersBulk))

	s.AddTool(mcp.NewTool(
		"update_answer",
		mcp.WithDescription("Update an existing answer."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		mcp.WithString("title", mcp.Description("New answer text")),
		mcp.WithString("background", mcp.Description("Answer image path returned by upload_image")),
		mcp.WithString("alt", mcp.Description("Alt text for the answer image")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result URL after a user picks this answer, e.g. '&color=blue'. Carries the selection into downstream lead/redirect URLs.")),
		mcp.WithNumber("has_right_answer", mcp.Description("Enable right/wrong scoring for this answer (works with content attributes_json gives_feedback): 0 or 1")),
		mcp.WithNumber("is_right_answer", mcp.Description("Mark this as the correct answer for a quiz question: 0 or 1")),
		mcp.WithNumber("is_mutually_exclusive", mcp.Description("In a multi-select question, selecting this answer deselects all others (e.g. a 'None of the above' option): 0 or 1")),
		mcp.WithString("cal_val", mcp.Description("Calculator contents only: this answer's calculator value, used by the content's cal_formula. Overrides the question's cal_val_default.")),
		mcp.WithString("search_query", mcp.Description("Searchable Product Finder only: search-index query run to fetch matching results when this answer is selected.")),
		mcp.WithString("search_filter", mcp.Description("Searchable Product Finder only: search-index filter applied when this answer is selected, e.g. 'color: [blue]'. At most 16383 characters.")),
		mcp.WithNumber("position", mcp.Description("Numeric position (order) of this answer within the question. Lower shows first.")),
		mcp.WithNumber("max_vote", mcp.Description("Cap this answer at this many votes; once reached it is disabled and disabled_msg is shown. 0 = unlimited.")),
		mcp.WithString("addon", mcp.Description("Extra metadata attached to this answer; forwarded to GTM events, Pixel events, webhooks and leads when the answer is selected.")),
		mcp.WithString("disabled_msg", mcp.Description("Message shown in place of this answer once it is disabled (e.g. after hitting max_vote).")),
	), withAuth(tools.UpdateAnswer))

	s.AddTool(mcp.NewTool(
		"delete_answer",
		mcp.WithDescription("Delete an answer from a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteAnswer))

	s.AddTool(mcp.NewTool(
		"clone_answers",
		mcp.WithDescription("Copy all answers from a source question to a target question, replacing the target's existing answers."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("source_question_id", mcp.Description("Question to copy answers from"), mcp.Required()),
		mcp.WithNumber("target_question_id", mcp.Description("Question to copy answers to (existing answers will be removed)"), mcp.Required()),
	), withAuth(tools.CloneAnswers))

	s.AddTool(mcp.NewTool(
		"get_answer_order",
		mcp.WithDescription("Get the current answer order (positions) for a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetAnswerOrder))

	s.AddTool(mcp.NewTool(
		"update_answer_order",
		mcp.WithDescription("Reorder answers in a question. Provide a JSON array of {id, position} objects."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithString("answers", mcp.Description(`JSON array of position objects, e.g. [{"id":1,"position":2},{"id":2,"position":1}]`), mcp.Required()),
	), withAuth(tools.UpdateAnswerOrder))

	// ── Results ───────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"add_result",
		mcp.WithDescription(`Add a result (outcome) screen to a content item. How a result gets selected for a user depends on the content type:
- test / scored quiz: by score range — the user's total points (from set_answer_result_point) fall within this result's min_c–max_c range.
- Calculator/Product Finder (is_calculator): by the value the cal_formula computes.
- Searchable Product Finder (is_searchable): by matching the answers' search_query/search_filter against this result's search / search2 terms.
Add a default result (is_default=1) as a fallback for users no other result matches.`),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("title", mcp.Description("Result title shown to the user"), mcp.Required()),
		mcp.WithString("desc", mcp.Description("Result description / body text")),
		mcp.WithString("background", mcp.Description("Result image path returned by upload_image")),
		mcp.WithString("alt", mcp.Description("Alt text for the result image")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result/redirect URL for this result, e.g. '&result=thanks'.")),
		mcp.WithString("url", mcp.Description("Optional call-to-action URL the result's button links to.")),
		mcp.WithString("url_text", mcp.Description("Label for the call-to-action button (used with url).")),
		mcp.WithString("search", mcp.Description("Searchable Product Finder: primary search terms used to match this result to answer-driven queries.")),
		mcp.WithString("search2", mcp.Description("Searchable Product Finder: secondary search terms for matching this result.")),
		mcp.WithNumber("min_c", mcp.Description("Lowest total score that maps to this result (test/scored content). The result shows when the user's points are between min_c and max_c.")),
		mcp.WithNumber("max_c", mcp.Description("Highest total score that maps to this result (test/scored content).")),
		mcp.WithNumber("is_default", mcp.Description("Make this the catch-all result, shown when no score range or search match applies: 0 (default) or 1.")),
		mcp.WithString("secondary_url", mcp.Description("URL for a secondary action button on the result. Overwritten by the DSC when the content is connected to a data source.")),
		mcp.WithString("secondary_url_text", mcp.Description("Label for the secondary action button (used with secondary_url).")),
		mcp.WithString("source_id", mcp.Description("Product ID for this result, used in GTM ecommerce events, conversion tracking and pixel codes. Overwritten by the DSC when the content is connected to a data source.")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddResult))

	s.AddTool(mcp.NewTool(
		"update_result",
		mcp.WithDescription("Update an existing result screen. See add_result for how results are matched to users. Only the fields you pass are changed."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		mcp.WithString("title", mcp.Description("New result title")),
		mcp.WithString("desc", mcp.Description("New result description / body text")),
		mcp.WithString("background", mcp.Description("Result image path returned by upload_image")),
		mcp.WithString("alt", mcp.Description("Alt text for the result image")),
		mcp.WithString("luv", mcp.Description("Lead URL variable: query string appended to the result/redirect URL for this result, e.g. '&result=thanks'.")),
		mcp.WithString("url", mcp.Description("Call-to-action URL the result's button links to.")),
		mcp.WithString("url_text", mcp.Description("Label for the call-to-action button (used with url).")),
		mcp.WithString("search", mcp.Description("Searchable Product Finder: primary search terms used to match this result to answer-driven queries.")),
		mcp.WithString("search2", mcp.Description("Searchable Product Finder: secondary search terms for matching this result.")),
		mcp.WithNumber("min_c", mcp.Description("Lowest total score that maps to this result (test/scored content). The result shows when the user's points are between min_c and max_c.")),
		mcp.WithNumber("max_c", mcp.Description("Highest total score that maps to this result (test/scored content).")),
		mcp.WithNumber("is_default", mcp.Description("Make this the catch-all result, shown when no score range or search match applies: 0 or 1.")),
		mcp.WithString("secondary_url", mcp.Description("URL for a secondary action button on the result. Overwritten by the DSC when the content is connected to a data source.")),
		mcp.WithString("secondary_url_text", mcp.Description("Label for the secondary action button (used with secondary_url).")),
		mcp.WithString("source_id", mcp.Description("Product ID for this result, used in GTM ecommerce events, conversion tracking and pixel codes. Overwritten by the DSC when the content is connected to a data source.")),
	), withAuth(tools.UpdateResult))

	s.AddTool(mcp.NewTool(
		"delete_result",
		mcp.WithDescription("Delete a result screen from a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteResult))

	s.AddTool(mcp.NewTool(
		"set_answer_result_point",
		mcp.WithDescription("Assign how many points an answer contributes toward a specific result. In tests/scored quizzes, points accumulate across the answers a user picks, and the result whose min_c–max_c range contains the total is shown. Call once per (answer, result) pair you want to weight."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID this point value is for"), mcp.Required()),
		mcp.WithNumber("content_result_id", mcp.Description("Result ID the points count toward"), mcp.Required()),
		mcp.WithNumber("point", mcp.Description("Points this answer adds to that result's score (≥ 0)"), mcp.Required()),
	), withAuth(tools.SetAnswerResultPoint))

	// ── Questions — conditions and order ─────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"get_content_conditions",
		mcp.WithDescription("List all questions in a content item that have display conditions attached."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetContentConditions))

	s.AddTool(mcp.NewTool(
		"add_question_condition",
		mcp.WithDescription("Add conditional logic / branching: gate a question on an earlier answer. By default the question is shown only to users who selected the given answer ('only people who voted for'); with condition_reverse it is shown only to users who did NOT select it ('only people who did not vote for'). With no conditions a question is shown to everyone. Alternative: update_question's conditions/condition_reverse params set all of a question's conditions in one call (that is how the dashboard editor does it)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("The question whose visibility is being gated"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("An answer from an earlier question that triggers the condition"), mcp.Required()),
		mcp.WithNumber("condition_reverse", mcp.Description("0 (default) = show the question only to users who selected the answer; 1 = show it only to users who did NOT select the answer.")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddQuestionCondition))

	s.AddTool(mcp.NewTool(
		"remove_question_condition",
		mcp.WithDescription("Remove a single answer from a question's display conditions."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID to remove from conditions"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveQuestionCondition))

	s.AddTool(mcp.NewTool(
		"clear_question_conditions",
		mcp.WithDescription("Remove all display conditions from a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.ClearQuestionConditions))

	s.AddTool(mcp.NewTool(
		"get_question_order",
		mcp.WithDescription("Get the current question order (positions) for a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetQuestionOrder))

	s.AddTool(mcp.NewTool(
		"update_question_order",
		mcp.WithDescription("Reorder questions in a content item. Provide a JSON array of {id, position} objects. An order that puts a conditioned question above the question its condition depends on is rejected with a 400 naming them; nothing is saved."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("questions", mcp.Description(`JSON array of position objects, e.g. [{"id":1,"position":2},{"id":2,"position":1}]`), mcp.Required()),
	), withAuth(tools.UpdateQuestionOrder))

	s.AddTool(mcp.NewTool(
		"get_question_inputs",
		mcp.WithDescription("Get paginated free-text answer inputs submitted by voters for a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page (default: 50)")),
		mcp.WithString("order", mcp.Description("Sort field: created_at (default), updated_at, id")),
		mcp.WithString("sort", mcp.Description("Sort direction: desc (default) or asc")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetQuestionInputs))

	// ── Lead attachment ───────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"set_content_lead",
		mcp.WithDescription("Attach a lead form to the cover screen of a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("lead_id", mcp.Description("Lead ID to attach"), mcp.Required()),
	), withAuth(tools.SetContentLead))

	s.AddTool(mcp.NewTool(
		"remove_content_lead",
		mcp.WithDescription("Remove the lead form from the cover screen of a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveContentLead))

	s.AddTool(mcp.NewTool(
		"set_question_lead",
		mcp.WithDescription("Attach a lead form to a question (fires when the question is answered, regardless of which answer is picked)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("lead_id", mcp.Description("Lead ID to attach"), mcp.Required()),
	), withAuth(tools.SetQuestionLead))

	s.AddTool(mcp.NewTool(
		"remove_question_lead",
		mcp.WithDescription("Remove the lead form from a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveQuestionLead))

	s.AddTool(mcp.NewTool(
		"set_answer_lead",
		mcp.WithDescription("Attach a lead form to a specific answer."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		mcp.WithNumber("lead_id", mcp.Description("Lead ID to attach"), mcp.Required()),
	), withAuth(tools.SetAnswerLead))

	s.AddTool(mcp.NewTool(
		"remove_answer_lead",
		mcp.WithDescription("Remove the lead form from a specific answer."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveAnswerLead))

	s.AddTool(mcp.NewTool(
		"set_result_lead",
		mcp.WithDescription("Attach a lead form to a result screen."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		mcp.WithNumber("lead_id", mcp.Description("Lead ID to attach"), mcp.Required()),
	), withAuth(tools.SetResultLead))

	s.AddTool(mcp.NewTool(
		"remove_result_lead",
		mcp.WithDescription("Remove the lead form from a result screen."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveResultLead))

	// ── Lead management ───────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_leads",
		mcp.WithDescription("List lead campaigns for this organization."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListLeads))

	s.AddTool(mcp.NewTool(
		"create_lead",
		mcp.WithDescription("Create a new lead campaign."),
		mcp.WithString("name", mcp.Description("Human-readable name for the lead"), mcp.Required()),
		mcp.WithString("type", mcp.Description("Lead type: 'input' (collect form fields from the user), 'redirect' (send the user to a URL via a CTA button), 'empty' (display-only: show an image and/or YouTube video with an optional button), 'internal_redirect' (legacy: jump to another Poltio content, redirect_url holds the target Content ID)"), mcp.Required()),
		mcp.WithString("msg", mcp.Description("Message displayed to the user")),
		mcp.WithString("fields", mcp.Description("Comma-separated input field names: gsm, email, name, comment")),
		mcp.WithString("title", mcp.Description("Window title")),
		mcp.WithString("button_value", mcp.Description("CTA button label")),
		mcp.WithString("redirect_url", mcp.Description("Redirect URL for redirect-type leads. Special values: '#next' advances to the next question instead of leaving; 'https://poltio.com/widget/{public_id}' opens another Poltio content; for internal_redirect leads this holds the target Content ID.")),
		mcp.WithString("ios_link", mcp.Description("Redirect URL override for users on iOS devices")),
		mcp.WithString("android_link", mcp.Description("Redirect URL override for users on Android devices")),
		mcp.WithString("youtube_id", mcp.Description("YouTube video ID to display inside the lead (typically used with the 'empty' display type)")),
		mcp.WithString("terms_conditions", mcp.Description("Terms and conditions text (markdown)")),
		mcp.WithString("terms_conditions2", mcp.Description("Second terms and conditions text (markdown), shown as a separate consent block")),
		mcp.WithString("image", mcp.Description("Image path for the lead")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1")),
		mcp.WithNumber("mandatory", mcp.Description("Non-dismissable lead: 0 or 1")),
		mcp.WithNumber("tc_optional", mcp.Description("Terms and conditions checkbox optional: 0 or 1 (default: 1)")),
		mcp.WithNumber("tc2_optional", mcp.Description("Second terms and conditions checkbox optional: 0 or 1 (default: 1)")),
		mcp.WithNumber("auto_open", mcp.Description("Auto-redirect to URL: 0 (default) or 1")),
		mcp.WithNumber("auto_open_delay", mcp.Description("Auto-redirect delay in milliseconds (default: 2500)")),
		mcp.WithNumber("open_minimized", mcp.Description("Open lead in minimized state by default: 0 (default) or 1. Cannot be combined with auto_open.")),
		mcp.WithNumber("delay", mcp.Description("Delay in milliseconds before loading the lead")),
		mcp.WithNumber("stop_set", mcp.Description("Stop the set after this lead's input: 0 (default) or 1. Only works on 'set' contents.")),
		mcp.WithNumber("dont_shorten", mcp.Description("Don't route the redirect URL through the Poltio short-link/click-tracking service: 0 (default) or 1")),
		mcp.WithString("link_target", mcp.Description("Link open target: blank, parent, self, or top")),
		mcp.WithString("tc_short", mcp.Description("Short text for the terms and conditions line")),
		mcp.WithString("tc2_short", mcp.Description("Short text for the second terms and conditions line")),
		mcp.WithString("tc_approve_button_label", mcp.Description("Custom button label for the accept section")),
		mcp.WithString("tc_reject_button_label", mcp.Description("Custom button label for the reject section")),
		mcp.WithString("tc2_approve_button_label", mcp.Description("Custom button label for the second accept section")),
		mcp.WithString("tc2_reject_button_label", mcp.Description("Custom button label for the second reject section")),
		mcp.WithString("custom_labels_json", mcp.Description(`Custom input field labels as JSON, e.g. {"email":"E-mail","gsm":"Phone"}`)),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateLead))

	s.AddTool(mcp.NewTool(
		"get_lead",
		mcp.WithDescription("Get a single lead campaign by ID."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetLead))

	s.AddTool(mcp.NewTool(
		"update_lead",
		mcp.WithDescription("Update a lead campaign. Only the fields you pass change; the rest are kept."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Human-readable name")),
		mcp.WithString("type", mcp.Description("Lead type: 'input' (collect form fields), 'redirect' (CTA button to a URL), 'empty' (display-only image/video), 'internal_redirect' (legacy: jump to another Poltio content)")),
		mcp.WithString("msg", mcp.Description("Message displayed to the user")),
		mcp.WithString("fields", mcp.Description("Comma-separated input field names: gsm, email, name, comment")),
		mcp.WithString("title", mcp.Description("Window title")),
		mcp.WithString("button_value", mcp.Description("CTA button label")),
		mcp.WithString("redirect_url", mcp.Description("Redirect URL. Special values: '#next' advances to the next question; 'https://poltio.com/widget/{public_id}' opens another Poltio content; for internal_redirect leads this holds the target Content ID.")),
		mcp.WithString("ios_link", mcp.Description("Redirect URL override for users on iOS devices")),
		mcp.WithString("android_link", mcp.Description("Redirect URL override for users on Android devices")),
		mcp.WithString("youtube_id", mcp.Description("YouTube video ID to display inside the lead (typically used with the 'empty' display type)")),
		mcp.WithString("terms_conditions", mcp.Description("Terms and conditions text (markdown)")),
		mcp.WithString("terms_conditions2", mcp.Description("Second terms and conditions text (markdown), shown as a separate consent block")),
		mcp.WithString("image", mcp.Description("Image path for the lead")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1")),
		mcp.WithNumber("mandatory", mcp.Description("Non-dismissable: 0 or 1")),
		mcp.WithNumber("tc_optional", mcp.Description("Terms and conditions checkbox optional: 0 or 1")),
		mcp.WithNumber("tc2_optional", mcp.Description("Second terms and conditions checkbox optional: 0 or 1")),
		mcp.WithNumber("auto_open", mcp.Description("Auto-redirect to URL: 0 or 1")),
		mcp.WithNumber("auto_open_delay", mcp.Description("Auto-redirect delay in milliseconds")),
		mcp.WithNumber("open_minimized", mcp.Description("Open lead in minimized state by default: 0 or 1. Cannot be combined with auto_open.")),
		mcp.WithNumber("delay", mcp.Description("Delay in milliseconds before loading the lead")),
		mcp.WithNumber("stop_set", mcp.Description("Stop the set after this lead's input: 0 or 1. Only works on 'set' contents.")),
		mcp.WithNumber("dont_shorten", mcp.Description("Don't route the redirect URL through the Poltio short-link/click-tracking service: 0 or 1")),
		mcp.WithString("link_target", mcp.Description("Link open target: blank, parent, self, or top")),
		mcp.WithString("tc_short", mcp.Description("Short text for the terms and conditions line")),
		mcp.WithString("tc2_short", mcp.Description("Short text for the second terms and conditions line")),
		mcp.WithString("tc_approve_button_label", mcp.Description("Custom button label for the accept section")),
		mcp.WithString("tc_reject_button_label", mcp.Description("Custom button label for the reject section")),
		mcp.WithString("tc2_approve_button_label", mcp.Description("Custom button label for the second accept section")),
		mcp.WithString("tc2_reject_button_label", mcp.Description("Custom button label for the second reject section")),
		mcp.WithString("custom_labels_json", mcp.Description(`Custom input field labels as JSON, e.g. {"email":"E-mail","gsm":"Phone"}`)),
	), withAuth(tools.UpdateLead))

	s.AddTool(mcp.NewTool(
		"delete_lead",
		mcp.WithDescription("Delete a lead campaign."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteLead))

	s.AddTool(mcp.NewTool(
		"get_lead_inputs",
		mcp.WithDescription("Get paginated user submissions collected through a lead form. Each row holds the submitted field values (name, email, phone/gsm, comment) plus session context such as play time, correct-answer count, and calculator score."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetLeadInputs))

	s.AddTool(mcp.NewTool(
		"get_lead_logs",
		mcp.WithDescription("Get paginated activation logs for a lead campaign — when and on which content the lead fired (time, lead id, content type, content id)."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetLeadLogs))

	s.AddTool(mcp.NewTool(
		"get_lead_codes",
		mcp.WithDescription("Get paginated coupon codes for a lead campaign. Each code includes redemption state: is_used, single_use, session_id, and used_at."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetLeadCodes))

	s.AddTool(mcp.NewTool(
		"add_lead_codes",
		mcp.WithDescription("Add one or more coupon codes to a lead campaign (one code per line)."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithString("codes", mcp.Description("Coupon codes, one per line"), mcp.Required()),
		mcp.WithNumber("single_use", mcp.Description("Each code can only be used once: 0 (default) or 1")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddLeadCodes))

	s.AddTool(mcp.NewTool(
		"delete_all_lead_codes",
		mcp.WithDescription("Remove ALL coupon codes from a lead campaign."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteAllLeadCodes))

	s.AddTool(mcp.NewTool(
		"update_lead_code",
		mcp.WithDescription("Update a single coupon code in a lead campaign. Every field is written, so read the current values with get_lead_codes first and pass back the ones you are not changing."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithString("lead_coupon_code_id", mcp.Description("Coupon code ID"), mcp.Required()),
		mcp.WithString("code", mcp.Description("Code value"), mcp.Required()),
		mcp.WithNumber("single_use", mcp.Description("Single-use flag: 0 or 1"), mcp.Required()),
		mcp.WithNumber("is_used", mcp.Description("Whether the code was already given out: 0 or 1. 0 makes a used code available again."), mcp.Required()),
	), withAuth(tools.UpdateLeadCode))

	s.AddTool(mcp.NewTool(
		"delete_lead_code",
		mcp.WithDescription("Delete a single coupon code from a lead campaign."),
		mcp.WithString("lead_id", mcp.Description("Lead ID"), mcp.Required()),
		mcp.WithString("lead_coupon_code_id", mcp.Description("Coupon code ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteLeadCode))

	// ── Pixel codes ───────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_pixel_codes",
		mcp.WithDescription("List pixel code snippets for this organization."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListPixelCodes))

	s.AddTool(mcp.NewTool(
		"create_pixel_code",
		mcp.WithDescription("Create a reusable pixel/tracking snippet. After creating it, attach it with the set_*_pixel_code tools to a content's cover, a question, an answer, or a result (view or click) so it fires at that exact point in the user's session — used for conversion tracking, retargeting, and analytics (Meta/Google/GTM etc.)."),
		mcp.WithString("name", mcp.Description("Human-readable name"), mcp.Required()),
		mcp.WithString("code", mcp.Description(`HTML snippet (img, iframe, or script tag) fired when this pixel is triggered. You may embed dynamic placeholder tokens that Poltio substitutes at fire time:
[parent_page_url] (URL of the page embedding the widget, escaped), [content_id], [content_title], [q_title], [q_number], [q_id], [a_title], [a_number], [a_id], [r_title], [r_number], [r_id], [r_source_id] (the product's ID from your data-source feed), [voter_id], [puid] (your own UUID passed on the widget URL), [session_id].
Example: <img src="https://t.example.com/e?contentId=[content_id]&answerId=[a_id]"/>.`), mcp.Required()),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreatePixelCode))

	s.AddTool(mcp.NewTool(
		"update_pixel_code",
		mcp.WithDescription("Update an existing pixel code snippet. Both name and code are written, so pass the current value (from list_pixel_codes) for the one you are not changing."),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Human-readable name"), mcp.Required()),
		mcp.WithString("code", mcp.Description(`HTML snippet (img, iframe, or script tag) fired when this pixel is triggered. You may embed dynamic placeholder tokens that Poltio substitutes at fire time:
[parent_page_url] (URL of the page embedding the widget, escaped), [content_id], [content_title], [q_title], [q_number], [q_id], [a_title], [a_number], [a_id], [r_title], [r_number], [r_id], [r_source_id] (the product's ID from your data-source feed), [voter_id], [puid] (your own UUID passed on the widget URL), [session_id].
Example: <img src="https://t.example.com/e?contentId=[content_id]&answerId=[a_id]"/>.`), mcp.Required()),
	), withAuth(tools.UpdatePixelCode))

	s.AddTool(mcp.NewTool(
		"delete_pixel_code",
		mcp.WithDescription("Delete a pixel code snippet."),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeletePixelCode))

	s.AddTool(mcp.NewTool(
		"set_content_pixel_code",
		mcp.WithDescription("Attach a pixel code to the cover screen of a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
	), withAuth(tools.SetContentPixelCode))

	s.AddTool(mcp.NewTool(
		"remove_content_pixel_code",
		mcp.WithDescription("Remove the pixel code from the cover screen of a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveContentPixelCode))

	s.AddTool(mcp.NewTool(
		"set_question_pixel_code",
		mcp.WithDescription("Attach a pixel code to all answers of a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
	), withAuth(tools.SetQuestionPixelCode))

	s.AddTool(mcp.NewTool(
		"remove_question_pixel_code",
		mcp.WithDescription("Remove the pixel code from all answers of a question."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveQuestionPixelCode))

	s.AddTool(mcp.NewTool(
		"set_answer_pixel_code",
		mcp.WithDescription("Attach a pixel code to a specific answer."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
	), withAuth(tools.SetAnswerPixelCode))

	s.AddTool(mcp.NewTool(
		"remove_answer_pixel_code",
		mcp.WithDescription("Remove the pixel code from a specific answer."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("question_id", mcp.Description("Question ID"), mcp.Required()),
		mcp.WithNumber("answer_id", mcp.Description("Answer ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveAnswerPixelCode))

	s.AddTool(mcp.NewTool(
		"set_result_pixel_code",
		mcp.WithDescription("Attach a pixel code to a result screen (fires on result view)."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
	), withAuth(tools.SetResultPixelCode))

	s.AddTool(mcp.NewTool(
		"remove_result_pixel_code",
		mcp.WithDescription("Remove the view pixel code from a result screen."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveResultPixelCode))

	s.AddTool(mcp.NewTool(
		"set_result_click_pixel_code",
		mcp.WithDescription("Attach a pixel code to a result screen's click/CTA action."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		mcp.WithNumber("pixel_code_id", mcp.Description("Pixel code ID"), mcp.Required()),
	), withAuth(tools.SetResultClickPixelCode))

	s.AddTool(mcp.NewTool(
		"remove_result_click_pixel_code",
		mcp.WithDescription("Remove the click pixel code from a result screen."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("result_id", mcp.Description("Result ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveResultClickPixelCode))

	// ── Themes ────────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_themes",
		mcp.WithDescription("List themes for this organization."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListThemes))

	s.AddTool(mcp.NewTool(
		"get_default_theme",
		mcp.WithDescription("Get the default theme values to use as a base when creating a new theme."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDefaultTheme))

	s.AddTool(mcp.NewTool(
		"get_theme",
		mcp.WithDescription("Get a single theme by ID."),
		mcp.WithNumber("theme_id", mcp.Description("Theme ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetTheme))

	s.AddTool(mcp.NewTool(
		"create_theme",
		mcp.WithDescription("Create a new theme. Call get_default_theme first to discover available fields, then pass overrides as fields_json."),
		mcp.WithString("name", mcp.Description("Internal name for the theme"), mcp.Required()),
		mcp.WithString("fields_json", mcp.Description("JSON object of theme fields to set (colors, fonts, radii, per-section styles like cover_*, question_*, result_*, gtm_id). Color values must be RGB like 'rgb(255, 0, 0)' or 'r,g,b' as returned by get_default_theme — not hex.")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateTheme))

	s.AddTool(mcp.NewTool(
		"update_theme",
		mcp.WithDescription("Update an existing theme's fields."),
		mcp.WithNumber("theme_id", mcp.Description("Theme ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("New internal name for the theme")),
		mcp.WithString("fields_json", mcp.Description("JSON object of theme fields to update. Color values must be RGB (as returned by get_theme), not hex."), mcp.Required()),
	), withAuth(tools.UpdateTheme))

	s.AddTool(mcp.NewTool(
		"find_theme",
		mcp.WithDescription("Auto-extract a theme (colors, fonts) from an existing web page URL — useful to match the widget's look to a customer's site. Returns suggested theme fields; save them with create_theme."),
		mcp.WithString("url", mcp.Description("Web page URL to extract theme styles from"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.FindTheme))

	s.AddTool(mcp.NewTool(
		"delete_theme",
		mcp.WithDescription("Delete a theme (fails if the theme is currently in use)."),
		mcp.WithNumber("theme_id", mcp.Description("Theme ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteTheme))

	// ── Dashboard ─────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"get_dashboard",
		mcp.WithDescription("Get account dashboard data including recent content, profile, and aggregate counters."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDashboard))

	s.AddTool(mcp.NewTool(
		"get_dashboard_summary",
		mcp.WithDescription("Get most recently active content stat summary for the dashboard."),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithNumber("take", mcp.Description("Number of items to return")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDashboardSummary))

	s.AddTool(mcp.NewTool(
		"get_dashboard_metrics",
		mcp.WithDescription("Get account-wide time-series metrics grouped by period."),
		mcp.WithString("period", mcp.Description("Grouping period: day, week, month, year"), mcp.Required()),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithString("metrics", mcp.Description("Comma-separated metric names (defaults to all): view, vote, voter, start, finish, undo, result_view, result_view_unique, result_click, result_click_unique, result_swipe, result_click_secondary, result_click_compare, result_click_compare_submit, result_click_compare_pdp, conversion, result_click_start_over, result_click_share, result_click_bundle")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDashboardMetrics))

	s.AddTool(mcp.NewTool(
		"get_dashboard_stats",
		mcp.WithDescription("Get account-wide aggregate stat totals (views, votes, voters, starts, finishes, result clicks, conversion, ...) for a date range. This is the summary the dashboard's stat cards show; use get_dashboard_metrics for time series."),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDashboardStats))

	// ── Sheet Hooks ───────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_sheet_hooks",
		mcp.WithDescription("List Google Sheet hooks for this organization."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithString("public_id", mcp.Description("Filter by content public_id")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListSheetHooks))

	s.AddTool(mcp.NewTool(
		"create_sheet_hook",
		mcp.WithDescription("Create a new Google Sheet hook to stream votes into a sheet in real time."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithString("sheet_id", mcp.Description("Google Sheet ID (from the sheet URL)"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Internal name for the hook")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1 (default: 1)")),
	), withAuth(tools.CreateSheetHook))

	s.AddTool(mcp.NewTool(
		"get_sheet_hook",
		mcp.WithDescription("Get details of a Google Sheet hook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSheetHook))

	s.AddTool(mcp.NewTool(
		"update_sheet_hook",
		mcp.WithDescription("Update an existing Google Sheet hook. Only the fields you pass change; the rest are kept."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithString("sheet_id", mcp.Description("New Google Sheet ID")),
		mcp.WithString("name", mcp.Description("New internal name")),
		mcp.WithString("public_id", mcp.Description("Content public identifier")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1")),
	), withAuth(tools.UpdateSheetHook))

	s.AddTool(mcp.NewTool(
		"delete_sheet_hook",
		mcp.WithDescription("Delete a Google Sheet hook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteSheetHook))

	s.AddTool(mcp.NewTool(
		"get_sheet_hook_logs",
		mcp.WithDescription("Get execution logs for a Google Sheet hook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSheetHookLogs))

	// ── Webhooks ──────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_webhooks",
		mcp.WithDescription("List webhooks for this organization."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithString("public_id", mcp.Description("Filter by content public_id")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListWebhooks))

	s.AddTool(mcp.NewTool(
		"create_webhook",
		mcp.WithDescription("Create a webhook to receive vote/session data in real time."),
		mcp.WithString("url", mcp.Description("Webhook endpoint URL"), mcp.Required()),
		mcp.WithString("public_id", mcp.Description("Content public_id (omit for account-wide hooks)")),
		mcp.WithString("name", mcp.Description("Internal name")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1 (default: 1)")),
		mcp.WithNumber("delay", mcp.Description("Delay in seconds before firing (dashboard default: 10)")),
		mcp.WithNumber("send_leads", mcp.Description("Include lead data: 0 or 1 (dashboard default: 1)")),
		mcp.WithNumber("send_answers", mcp.Description("Include answer data: 0 or 1 (dashboard default: 1)")),
		mcp.WithNumber("account_wide", mcp.Description("Fire for all content in account: 0 (default) or 1. At most 2 account-wide webhooks are allowed.")),
		mcp.WithNumber("incomplete_send", mcp.Description("Fire for incomplete sessions: 0 (default) or 1")),
		mcp.WithNumber("incomplete_delay", mcp.Description("Seconds from session start to trigger incomplete webhook. Must be at least 60 and not less than delay (dashboard default: 60).")),
		mcp.WithNumber("use_oauth", mcp.Description("Enable OAuth authentication for webhook: 0 or 1")),
		mcp.WithString("oauth_login_endpoint", mcp.Description("OAuth token API endpoint (required with use_oauth)")),
		mcp.WithString("oauth_request_body_json", mcp.Description("Additional OAuth request body fields as JSON")),
		mcp.WithString("oauth_request_headers_json", mcp.Description("Additional OAuth request headers as JSON")),
	), withAuth(tools.CreateWebhook))

	s.AddTool(mcp.NewTool(
		"get_webhook",
		mcp.WithDescription("Get details of a webhook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetWebhook))

	s.AddTool(mcp.NewTool(
		"update_webhook",
		mcp.WithDescription("Update an existing webhook. Only the fields you pass change; the rest are kept."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithString("url", mcp.Description("New endpoint URL")),
		mcp.WithString("name", mcp.Description("New internal name")),
		mcp.WithNumber("is_active", mcp.Description("Active state: 0 or 1")),
		mcp.WithNumber("delay", mcp.Description("Delay in seconds")),
		mcp.WithNumber("send_leads", mcp.Description("Include lead data: 0 or 1")),
		mcp.WithNumber("send_answers", mcp.Description("Include answer data: 0 or 1")),
		mcp.WithString("public_id", mcp.Description("Content public_id")),
		mcp.WithNumber("account_wide", mcp.Description("Fire for all content in account: 0 or 1")),
		mcp.WithNumber("incomplete_send", mcp.Description("Fire for incomplete sessions: 0 or 1")),
		mcp.WithNumber("incomplete_delay", mcp.Description("Seconds from session start to trigger incomplete webhook")),
		mcp.WithNumber("use_oauth", mcp.Description("Enable OAuth authentication for webhook: 0 or 1")),
		mcp.WithString("oauth_login_endpoint", mcp.Description("OAuth token API endpoint")),
		mcp.WithString("oauth_request_body_json", mcp.Description("Additional OAuth request body fields as JSON")),
		mcp.WithString("oauth_request_headers_json", mcp.Description("Additional OAuth request headers as JSON")),
	), withAuth(tools.UpdateWebhook))

	s.AddTool(mcp.NewTool(
		"delete_webhook",
		mcp.WithDescription("Delete a webhook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteWebhook))

	s.AddTool(mcp.NewTool(
		"get_webhook_logs",
		mcp.WithDescription("Get execution logs for a webhook."),
		mcp.WithNumber("hook_id", mcp.Description("Hook ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetWebhookLogs))

	// ── Vote / Stats ──────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"get_voters",
		mcp.WithDescription("Get paginated list of voters for a content item."),
		mcp.WithString("public_id", mcp.Description("Content public identifier"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number (default: 1)")),
		mcp.WithNumber("per_page", mcp.Description("Results per page: 1–500 (default: 5)")),
		mcp.WithNumber("download", mcp.Description("Pass 1 to request the report as a downloadable file instead of inline data. Omit for normal paginated results.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetVoters))

	s.AddTool(mcp.NewTool(
		"get_conversion_time_stats",
		mcp.WithDescription("Get conversion time-series stats for the whole account or a specific content item."),
		mcp.WithNumber("content_id", mcp.Description("Filter to a specific content item by its integer ID (optional)")),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD)")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD)")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetConversionTimeStats))

	// ── Reports ───────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_reports",
		mcp.WithDescription("List downloadable report requests."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListReports))

	s.AddTool(mcp.NewTool(
		"create_report",
		mcp.WithDescription("Request a new downloadable report (sent to your account email)."),
		mcp.WithString("report", mcp.Description("Report type: content-sessions or content-voters (pass public_id), voter-leads (pass base_id = the lead ID), answer-voters (pass target_ids = answer IDs)"), mcp.Required()),
		mcp.WithString("public_id", mcp.Description("Content public_id for content-scoped reports (content-sessions, content-voters)")),
		mcp.WithNumber("base_id", mcp.Description("Base entity ID, e.g. the lead ID for voter-leads reports")),
		mcp.WithString("target_ids", mcp.Description("Comma-separated answer IDs for answer-voters reports")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateReport))

	// ── Data Sources ──────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_data_sources",
		mcp.WithDescription("List the Sources (data sources) connected to this account. A Source connects your products or services to Poltio in XML, JSON or CSV format so they can be used as AI recommendations. Each row carries a status: draft (submitted, waiting for approval), review (in review), pending (waiting for processing), processing (being imported), synced (up to date with no errors), failed (failed while importing), rejected or removed."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListDataSources))

	s.AddTool(mcp.NewTool(
		"create_data_source",
		mcp.WithDescription("Add a new Source from a feed URL (e.g. a Shopify XML or JSON feed) — step 1 of the panel's flow. Poltio then works out which fields the feed carries: read them with get_data_source_attributes (step 2), match them to attributes that can be used for product recommendations with set_data_source_elements (step 3), then save the mappings and start importing the products with publish_data_source (step 4). Once the products are in, build a Product Finder on top with create_product_finder (step 5). For a CSV file use create_csv_data_source instead.\n\nA shopify Source works differently: there is no feed to fetch, so no analysis runs and get_data_source_attributes and refresh_data_source_format have nothing to read. Map the elements you expect with set_data_source_elements, call publish_data_source (which marks it synced rather than queueing an import), and put the products in yourself with create_data_source_items — that is also the path the Shopify integration's webhooks use."),
		mcp.WithString("name", mcp.Description("Human-readable name (min 3 characters)"), mcp.Required()),
		mcp.WithString("source", mcp.Description("Fully qualified feed URL — or, when type is shopify, the shop ID rather than a URL"), mcp.Required()),
		mcp.WithString("type", mcp.Description("Feed format: xml, json, csv, or shopify"), mcp.Required()),
		mcp.WithString("items_path", mcp.Description("For xml/json feeds: the repeating item node or path, e.g. 'item' for RSS/Google Shopping feeds or 'product' for custom feeds. Without it an xml feed can import 0 items.")),
		mcp.WithString("user_agent", mcp.Description("Custom User-Agent to fetch the feed with, when the origin blocks the default one")),
		mcp.WithString("notes", mcp.Description("Optional notes stored with the data source")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateDataSource))

	s.AddTool(mcp.NewTool(
		"create_csv_data_source",
		mcp.WithDescription("Add a new Source by uploading a CSV file, the panel's \"Upload CSV File\" option. The record is created as type 'csv'; read its columns with get_data_source_attributes, match them with set_data_source_elements, then save and start the import with publish_data_source."),
		mcp.WithString("name", mcp.Description("Human-readable name for the data source"), mcp.Required()),
		mcp.WithString("file_base64", mcp.Description("Base64-encoded CSV content. The decoded file must not exceed 2 MiB."), mcp.Required()),
		mcp.WithString("filename", mcp.Description("Filename, defaults to data.csv")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateCSVDataSource))

	s.AddTool(mcp.NewTool(
		"create_xml_data_source",
		mcp.WithDescription("Add a new Source from a remote XML feed, with the repeating item node set explicitly. A convenience wrapper over create_data_source with type xml — the importer reads the feed itself, so the Source stays in sync. Continue with get_data_source_attributes, set_data_source_elements and publish_data_source."),
		mcp.WithString("name", mcp.Description("Human-readable name for the data source"), mcp.Required()),
		mcp.WithString("feed_url", mcp.Description("Fully qualified URL of the XML feed"), mcp.Required()),
		mcp.WithString("items_path", mcp.Description("Name of the repeating item node, e.g. 'item' for RSS/Google Shopping feeds or 'product' for custom feeds"), mcp.Required()),
		mcp.WithString("user_agent", mcp.Description("Custom User-Agent to fetch the feed with, when the origin blocks the default one")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateXMLDataSource))

	s.AddTool(mcp.NewTool(
		"get_data_source",
		mcp.WithDescription("Get one Source with its status, notes, saved attribute mappings (elements / data_source_item_elements) and the cached feed analysis (analysis, analysis_status)."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDataSource))

	s.AddTool(mcp.NewTool(
		"get_data_source_attributes",
		mcp.WithDescription("Read the attributes/columns Poltio found in a Source's feed, with example values, suggested mappings and the number of products detected — step 2 of the flow, the panel's \"we were able to import fields from your source\". Poltio works out which fields the feed carries in the background: while it is still doing that this answers {\"status\":\"processing\"} — wait about 2 minutes and call again. Feed changed since? Use refresh_data_source_format."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDataSourceAttributes))

	s.AddTool(mcp.NewTool(
		"set_data_source_elements",
		mcp.WithDescription("Match a Source's attributes/columns to the roles Poltio uses for product recommendations — step 3, and it must be done before publish_data_source: save the mappings first, then queue the import. The mandatory roles are 'id', 'name', 'url' and 'image'; the importer rejects a Source without them. Extra columns worth keeping can go in as 'generic'. Each mapping is saved with its own request, so a partial result is reported rather than losing the ones that worked. A mapping already saved is listed apart and left as it is, so a retry is safe. Adjust one afterwards with update_data_source_element, or drop it with delete_data_source_element."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithString("elements_json", mcp.Description("JSON array of {\"element\": \"<column path from get_data_source_attributes>\", \"type\": \"<element type>\"}. Types: generic, id, gtin, name, condition, description, price, sale_price, image, url, brand, product_type. Optional per element: slug, namespace (prefix a flat feed groups keys under, e.g. 'g' for g_title), and for one branch of a repeating node is_array, array_first_level, array_first_path, array_first_key. Example: [{\"element\":\"id\",\"type\":\"id\"},{\"element\":\"title\",\"type\":\"name\"},{\"element\":\"url\",\"type\":\"url\"},{\"element\":\"image\",\"type\":\"image\"},{\"element\":\"price\",\"type\":\"price\"}]"), mcp.Required()),
	), withAuth(tools.SetDataSourceElements))

	s.AddTool(mcp.NewTool(
		"publish_data_source",
		mcp.WithDescription("Start importing the Source's products — step 4, the panel's \"save the fields and start importing the products\" (the API's mark-ready). Save the mappings with set_data_source_elements first: the importer rejects a Source without the mandatory 'id', 'name', 'image' and 'url' roles, and answers with the ones still needed in missing_elements. A Source already importing is not an error — it is already in the state you wanted. Watch it reach status 'synced' with list_data_sources ('failed' or 'xml-error' means the import broke), and check the products landed with get_data_source_items."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID (from list_data_sources or create_data_source)"), mcp.Required()),
	), withAuth(tools.PublishDataSource))

	s.AddTool(mcp.NewTool(
		"get_data_source_items",
		mcp.WithDescription("Get a Source's imported products — the panel's Source Product List — to check the import worked. Fixed at 25 products per page."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDataSourceItems))

	s.AddTool(mcp.NewTool(
		"delete_data_source",
		mcp.WithDescription("Delete a Source. Any Product Finder built on it stops being fed."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteDataSource))

	s.AddTool(mcp.NewTool(
		"update_data_source",
		mcp.WithDescription("Rename a Source, or point it at a different feed. Changing type, source or items_path re-reads the feed and rebuilds the field list, so read it again with get_data_source_attributes afterwards."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("New name (min 3 characters)")),
		mcp.WithString("type", mcp.Description("Feed format: xml, json or csv")),
		mcp.WithString("source", mcp.Description("New fully qualified feed URL")),
		mcp.WithString("items_path", mcp.Description("Repeating item node or path within the feed")),
		mcp.WithString("user_agent", mcp.Description("Custom User-Agent to fetch the feed with")),
	), withAuth(tools.UpdateDataSource))

	s.AddTool(mcp.NewTool(
		"refresh_data_source_format",
		mcp.WithDescription("Re-read the feed and rebuild the field list, discarding what was worked out before. Answers immediately with {\"status\":\"processing\"}; read the rebuilt list with get_data_source_attributes in about 2 minutes."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
	), withAuth(tools.RefreshDataSourceFormat))

	s.AddTool(mcp.NewTool(
		"get_data_source_elements",
		mcp.WithDescription("List the attribute mappings saved on a Source, with their ids and slugs. The ids are what update_data_source_element, delete_data_source_element and a Product Finder's 'element' (Source Element) parameter refer to. The slugs are what result templates address products by, as {item.<slug>}."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDataSourceElements))

	s.AddTool(mcp.NewTool(
		"update_data_source_element",
		mcp.WithDescription("Change one saved attribute mapping, typically to give a column a different role."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithNumber("element_id", mcp.Description("Element ID from get_data_source_elements"), mcp.Required()),
		mcp.WithString("type", mcp.Description("Role: generic, id, gtin, name, condition, description, price, sale_price, image, url, brand, product_type")),
		mcp.WithString("element", mcp.Description("Attribute/column path in the feed")),
		mcp.WithString("slug", mcp.Description("Slug the element is addressed by")),
		mcp.WithString("namespace", mcp.Description("Namespace prefix the feed groups this key under")),
	), withAuth(tools.UpdateDataSourceElement))

	s.AddTool(mcp.NewTool(
		"delete_data_source_element",
		mcp.WithDescription("Remove an attribute mapping from a Source. Dropping one of the mandatory roles (id, name, image, url) blocks the next publish_data_source."),
		mcp.WithNumber("data_source_id", mcp.Description("Data source ID"), mcp.Required()),
		mcp.WithNumber("element_id", mcp.Description("Element ID from get_data_source_elements"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteDataSourceElement))

	s.AddTool(mcp.NewTool(
		"upload_data_source",
		mcp.WithDescription("Upload a file (JSON, XML, CSV, or TXT) as a new Source."),
		mcp.WithString("file_base64", mcp.Description("Base64-encoded file content. The decoded file must not exceed 2 MiB."), mcp.Required()),
		mcp.WithString("filename", mcp.Description("Filename with extension, e.g. feed.json, data.csv"), mcp.Required()),
	), withAuth(tools.UploadDataSource))

	s.AddTool(mcp.NewTool(
		"get_data_source_item",
		mcp.WithDescription("Read one product from a Source, with its mapped element values. The item can be addressed by its Poltio ID or by its source_id — the identifier the feed itself uses for the product."),
		mcp.WithNumber("data_source_id", mcp.Description("Source ID"), mcp.Required()),
		mcp.WithString("item", mcp.Description("The item's Poltio ID or its source_id from the feed"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetDataSourceItem))

	s.AddTool(mcp.NewTool(
		"create_data_source_items",
		mcp.WithDescription("Add products to a Source without re-importing the whole feed — the panel's manual item entry, and the path Shopify sources use. Each item needs an identifier (source_id or id), a title (name or title) and a link (url, link or handle); any other keys are matched against the Source's mapped elements, so run get_data_source_elements first to see the slugs available. Adding an item whose source_id already exists updates that item instead of duplicating it."),
		mcp.WithNumber("data_source_id", mcp.Description("Source ID"), mcp.Required()),
		mcp.WithString("items_json", mcp.Description(`One product as a JSON object, or up to 100 as a JSON array. Example: [{"source_id":"SKU-1","name":"Blue Shirt","url":"https://shop.example/1","price":"19.90"}]`), mcp.Required()),
	), withAuth(tools.CreateDataSourceItems))

	s.AddTool(mcp.NewTool(
		"update_data_source_item",
		mcp.WithDescription("Replace one product in a Source. Fields you leave out of item_json keep their stored value for source_id, name and url; other element values are taken from the payload as given."),
		mcp.WithNumber("data_source_id", mcp.Description("Source ID"), mcp.Required()),
		mcp.WithString("item", mcp.Description("The item's Poltio ID or its source_id from the feed"), mcp.Required()),
		mcp.WithString("item_json", mcp.Description(`The product as a JSON object, e.g. {"name":"Blue Shirt","price":"24.90"}`), mcp.Required()),
	), withAuth(tools.UpdateDataSourceItem))

	s.AddTool(mcp.NewTool(
		"delete_data_source_item",
		mcp.WithDescription("Remove one product from a Source. A re-import of the feed brings it back if it is still present there."),
		mcp.WithNumber("data_source_id", mcp.Description("Source ID"), mcp.Required()),
		mcp.WithString("item", mcp.Description("The item's Poltio ID or its source_id from the feed"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteDataSourceItem))

	// ── Product Finders (data source contents) ────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_product_finders",
		mcp.WithDescription("List the Product Finders in this account. A Product Finder (data source content, DSC) connects a Source to a content and controls how the matching products are displayed, filtered and tracked. Each row carries the content it binds, including its public_id."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Rows per page of this listing, 1-100 (default 25) — unrelated to a finder's own per_page setting")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListProductFinders))

	s.AddTool(mcp.NewTool(
		"get_product_finder",
		mcp.WithDescription("Get one Product Finder with the content it binds and its Searchable Fields."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetProductFinder))

	s.AddTool(mcp.NewTool(
		"create_product_finder",
		mcp.WithDescription("Create a Product Finder — step 5, the panel's \"name the product finder and create it\". Pick a Source and give the finder a name; the rest can be configured afterwards. Leave content_id empty and a new content is created for it, with the products going in as results in the background — rename that content with update_content later. That content is generated by the API, which applies no display options, so it starts on the legacy design: read its public_id with get_product_finder and set options_json {\"design\":\"2026-01\"} via update_content to put it on the current one. Import the Source first (publish_data_source), then define what is searchable with add_product_finder_field. Result Card templates address a product's values as {item.<slug>}, using the slugs from get_data_source_elements — e.g. \"{item.name} - {item.brand}\"; those are the saved mapping's slugs, not the raw feed column names. A product whose title or URL comes out empty is dropped from the results. The response carries the numeric content_id but not the content's public_id — read that with get_product_finder."),
		mcp.WithString("name", mcp.Description("Name of the Product Finder"), mcp.Required()),
		mcp.WithNumber("data_source_id", mcp.Description("ID of the Source whose products feed this finder"), mcp.Required()),
		mcp.WithNumber("content_id", mcp.Description("The products go into this content — its NUMERIC id, not its public_id. Leave empty and a new content is created for it.")),
		mcp.WithString("result_title", mcp.Description("Result Card: template for the result title; defaults to the item's name")),
		mcp.WithString("result_desc", mcp.Description("Result Card: template for the result description; defaults to the item's description")),
		mcp.WithString("result_url", mcp.Description("Result Card: template for the result URL; defaults to the item's url")),
		mcp.WithString("result_button_text", mcp.Description("Result Card: label of the button on each result")),
		mcp.WithString("secondary_result_url", mcp.Description("Result Card: template for a second result URL")),
		mcp.WithString("secondary_result_button_text", mcp.Description("Result Card: label of the second button")),
		mcp.WithString("filter_desc", mcp.Description("Result Card: filter description shown to users")),
		mcp.WithString("price_text", mcp.Description("Price: template for the price shown on result cards")),
		mcp.WithString("old_price_text", mcp.Description("Price: template for the old price")),
		mcp.WithString("alt", mcp.Description("Result Card: image alt text template")),
		mcp.WithNumber("price_format", mcp.Description("Price: format price values, 0 or 1")),
		mcp.WithNumber("old_price_text_strike", mcp.Description("Price: strike through old price, 0 or 1")),
		mcp.WithNumber("display_price_discount_percent", mcp.Description("Price: display discount percentage, 0 or 1")),
		mcp.WithNumber("per_page", mcp.Description("Query: products per page, between 1 and 10 (defaults to 5)")),
		mcp.WithString("default_filters", mcp.Description("Query: filters applied to every search")),
		mcp.WithString("include_fields", mcp.Description("Query: fields returned with each product")),
		mcp.WithString("score_filters", mcp.Description("Query: filters that influence scoring")),
		mcp.WithNumber("pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired for this finder")),
		mcp.WithNumber("click_pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired when a result is clicked")),
		mcp.WithNumber("secondary_click_pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired on the secondary button")),
		mcp.WithNumber("lead_id", mcp.Description("Tracking & Leads: lead form used on the results")),
		mcp.WithString("search_replace_options_json", mcp.Description("Search & replace rules applied to result text, as a JSON object")),
	), withAuth(tools.CreateProductFinder))

	s.AddTool(mcp.NewTool(
		"update_product_finder",
		mcp.WithDescription("Update a Product Finder: the Source and content it binds (General), the Result Card templates, Price display, Tracking & Leads, or the Query settings. Templates address a product's values as {item.<slug>} with the slugs from get_data_source_elements. Only the parameters you pass are changed."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Name of the Product Finder")),
		mcp.WithNumber("data_source_id", mcp.Description("ID of the Source whose products feed this finder")),
		mcp.WithNumber("content_id", mcp.Description("The content the products go into — its NUMERIC id, not its public_id")),
		mcp.WithString("result_title", mcp.Description("Result Card: template for the result title")),
		mcp.WithString("result_desc", mcp.Description("Result Card: template for the result description")),
		mcp.WithString("result_url", mcp.Description("Result Card: template for the result URL")),
		mcp.WithString("result_button_text", mcp.Description("Result Card: label of the button on each result")),
		mcp.WithString("secondary_result_url", mcp.Description("Result Card: template for a second result URL")),
		mcp.WithString("secondary_result_button_text", mcp.Description("Result Card: label of the second button")),
		mcp.WithString("filter_desc", mcp.Description("Result Card: filter description shown to users")),
		mcp.WithString("price_text", mcp.Description("Price: template for the price shown on result cards")),
		mcp.WithString("old_price_text", mcp.Description("Price: template for the old price")),
		mcp.WithString("alt", mcp.Description("Result Card: image alt text template")),
		mcp.WithNumber("price_format", mcp.Description("Price: format price values, 0 or 1")),
		mcp.WithNumber("old_price_text_strike", mcp.Description("Price: strike through old price, 0 or 1")),
		mcp.WithNumber("display_price_discount_percent", mcp.Description("Price: display discount percentage, 0 or 1")),
		mcp.WithNumber("per_page", mcp.Description("Query: products per page, between 1 and 10")),
		mcp.WithString("default_filters", mcp.Description("Query: filters applied to every search")),
		mcp.WithString("include_fields", mcp.Description("Query: fields returned with each product")),
		mcp.WithString("score_filters", mcp.Description("Query: filters that influence scoring")),
		mcp.WithNumber("pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired for this finder")),
		mcp.WithNumber("click_pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired when a result is clicked")),
		mcp.WithNumber("secondary_click_pixel_code_id", mcp.Description("Tracking & Leads: pixel code fired on the secondary button")),
		mcp.WithNumber("lead_id", mcp.Description("Tracking & Leads: lead form used on the results")),
		mcp.WithString("search_replace_options_json", mcp.Description("Search & replace rules applied to result text, as a JSON object")),
	), withAuth(tools.UpdateProductFinder))

	s.AddTool(mcp.NewTool(
		"delete_product_finder",
		mcp.WithDescription("Delete a Product Finder. The Source and its products are left alone."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteProductFinder))

	s.AddTool(mcp.NewTool(
		"add_product_finder_field",
		mcp.WithDescription("Define a Searchable Field on a Product Finder — the last step. Every element of the connected Source can become one: define the ones that should be searched, filtered or sorted. Pass either element (a Source Element: an element id from get_data_source_elements) or field (a Standard Field: a built-in product column such as name, brand, price). The panel picks the type by the element's role — name is primary, description/image/url are secondary, price/sale_price are filter_numeric, and anything else is filter_string, which is what a plain feed column usually is. Defining the same field twice updates it rather than duplicating it."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithString("type", mcp.Description("primary (the field searches match against), secondary (also searched), filter_string (single-choice filter), filter_string_multi (multi-choice filter), filter_numeric (numeric range filter), filter_bool (yes/no filter)"), mcp.Required()),
		mcp.WithNumber("element", mcp.Description("Source Element: element ID from get_data_source_elements. Required unless field is given")),
		mcp.WithString("field", mcp.Description("Standard Field: a built-in product column, e.g. name, brand, price. Required unless element is given")),
		mcp.WithString("label", mcp.Description("Label shown to users; defaults to the standard field name or the source element's slug")),
		mcp.WithNumber("normalize", mcp.Description("Normalize values before matching: 0 or 1")),
		mcp.WithNumber("optional", mcp.Description("Items missing this field still match: 0 or 1 (default 1)")),
		mcp.WithNumber("index", mcp.Description("Include in the search index: 0 or 1 (default 1)")),
		mcp.WithNumber("use_as_source_id", mcp.Description("Treat this field as the item's identity: 0 or 1")),
		mcp.WithNumber("is_sortable", mcp.Description("Allow sorting results by this field: 0 or 1")),
	), withAuth(tools.AddProductFinderField))

	s.AddTool(mcp.NewTool(
		"update_product_finder_field",
		mcp.WithDescription("Update a Searchable Field of a Product Finder — its type, label or options. Only the parameters you pass are changed."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithNumber("field_id", mcp.Description("Field ID from get_product_finder"), mcp.Required()),
		mcp.WithString("type", mcp.Description("primary, secondary, filter_string, filter_string_multi, filter_numeric or filter_bool")),
		mcp.WithNumber("element", mcp.Description("Source Element: element ID from get_data_source_elements")),
		mcp.WithString("field", mcp.Description("Standard Field: a built-in product column, e.g. name, brand, price")),
		mcp.WithString("label", mcp.Description("Label shown to users")),
		mcp.WithNumber("normalize", mcp.Description("Normalize values before matching: 0 or 1")),
		mcp.WithNumber("optional", mcp.Description("Items missing this field still match: 0 or 1")),
		mcp.WithNumber("index", mcp.Description("Include in the search index: 0 or 1")),
		mcp.WithNumber("use_as_source_id", mcp.Description("Treat this field as the item's identity: 0 or 1")),
		mcp.WithNumber("is_sortable", mcp.Description("Allow sorting results by this field: 0 or 1")),
	), withAuth(tools.UpdateProductFinderField))

	s.AddTool(mcp.NewTool(
		"delete_product_finder_field",
		mcp.WithDescription("Remove a Searchable Field from a Product Finder."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithNumber("field_id", mcp.Description("Field ID from get_product_finder"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteProductFinderField))

	s.AddTool(mcp.NewTool(
		"add_product_finder_filter",
		mcp.WithDescription("Add a Content Filter to a Product Finder — a rule that narrows which products of the connected Source the finder may return at all. Unlike a Searchable Field, which the user filters with, this one is fixed by you: \"only products where brand equals Acme\", \"only products whose name contains Pro\". Point it at an element from get_data_source_elements and give the value to match."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithNumber("element", mcp.Description("Source Element: element ID from get_data_source_elements. Must belong to the Source this finder is connected to"), mcp.Required()),
		mcp.WithString("value", mcp.Description("The value to match against")),
		mcp.WithString("operator", mcp.Description("equals (default) or contains")),
		mcp.WithString("type", mcp.Description("val (default, match the element's value) or attribute (match an XML attribute)")),
		mcp.WithString("value_type", mcp.Description("What the element holds: generic (default), id, gtin, name, condition, description, price, sale_price, image, url, brand, product_type")),
		mcp.WithString("name", mcp.Description("Label for the filter; defaults to the element's slug")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.AddProductFinderFilter))

	s.AddTool(mcp.NewTool(
		"update_product_finder_filter",
		mcp.WithDescription("Update a Content Filter on a Product Finder. Only the parameters you pass are changed."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithNumber("filter_id", mcp.Description("Filter ID from get_product_finder"), mcp.Required()),
		mcp.WithNumber("element", mcp.Description("Source Element: element ID from get_data_source_elements")),
		mcp.WithString("value", mcp.Description("The value to match against")),
		mcp.WithString("operator", mcp.Description("equals or contains")),
		mcp.WithString("type", mcp.Description("val or attribute")),
		mcp.WithString("value_type", mcp.Description("generic, id, gtin, name, condition, description, price, sale_price, image, url, brand or product_type")),
		mcp.WithString("name", mcp.Description("Label for the filter")),
	), withAuth(tools.UpdateProductFinderFilter))

	s.AddTool(mcp.NewTool(
		"delete_product_finder_filter",
		mcp.WithDescription("Remove a Content Filter from a Product Finder, widening it back to the Source's full catalogue."),
		mcp.WithNumber("product_finder_id", mcp.Description("Product finder (DSC) ID"), mcp.Required()),
		mcp.WithNumber("filter_id", mcp.Description("Filter ID from get_product_finder"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteProductFinderFilter))

	// ── Domains ───────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_domains",
		mcp.WithDescription("List custom domains configured for this account."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListDomains))

	s.AddTool(mcp.NewTool(
		"create_domain",
		mcp.WithDescription("Add a new custom domain. It must be a subdomain (e.g. quiz.example.com), not an apex domain, an IP address or a Poltio domain. Then add a CNAME record from the domain to the verification_record that list_domains shows for it; Poltio checks every few minutes, then issues the SSL certificate (usually 15–60 minutes, up to 72 hours). A domain whose CNAME isn't found within 7 days is removed. Make it the default with update_domain once its status is live."),
		mcp.WithString("domain", mcp.Description("Subdomain, e.g. quiz.yourdomain.com"), mcp.Required()),
	), withAuth(tools.CreateDomain))

	s.AddTool(mcp.NewTool(
		"update_domain",
		mcp.WithDescription("Make a live custom domain the default one, or stop it being the default. The domain name itself cannot be changed after creation — delete and re-create instead."),
		mcp.WithNumber("domain_id", mcp.Description("Domain ID"), mcp.Required()),
		mcp.WithNumber("is_default", mcp.Description("Set as default: 0 or 1. Only allowed once the domain's status is live (see list_domains)."), mcp.Required()),
	), withAuth(tools.UpdateDomain))

	s.AddTool(mcp.NewTool(
		"delete_domain",
		mcp.WithDescription("Delete a custom domain."),
		mcp.WithNumber("domain_id", mcp.Description("Domain ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteDomain))

	// ── Widgets ───────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_widgets",
		mcp.WithDescription("List your existing dynamic widgets."),
		mcp.WithNumber("page", mcp.Description("Page number")),
		mcp.WithNumber("per_page", mcp.Description("Results per page")),
		mcp.WithString("public_id", mcp.Description("Filter by content public_id")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListWidgets))

	s.AddTool(mcp.NewTool(
		"create_widget",
		mcp.WithDescription("Create a Dynamic Widget: a placement rule that auto-loads a chosen content item on your site through the Poltio embed snippet, either on every page or only on specific page URLs. Lets you swap which content shows where without editing your site code."),
		mcp.WithString("public_id", mcp.Description("Public ID of the content this widget displays"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Internal name for the widget"), mcp.Required()),
		mcp.WithNumber("is_default", mcp.Description("Legacy \"show on all pages\" switch: 0 (default) or 1. The widget script ignores it — for every page, pass urls=https://yourdomain.com/* instead.")),
		mcp.WithNumber("is_active", mcp.Description("Enable the widget: 0 or 1")),
		mcp.WithString("urls", mcp.Description("Comma-separated page URL rules where this widget appears. Each is a full URL with a lowercase domain and a path (https://shop.com/, not https://shop.com). End with /* to match the pages under a path: https://shop.com/category/* matches /category/ and everything below it, but not /category itself, so add https://shop.com/category as well to cover the category page. https://shop.com/* covers the whole site, home page included; * works only as a trailing /*, not with a ?query, and a lone * matches nothing. The #fragment is ignored. A URL may be attached to at most 3 widgets.")),
		mcp.WithString("starts_at", mcp.Description("Schedule start: only show the widget from this moment, format 'YYYY-MM-DD HH:MM:SS'")),
		mcp.WithString("ends_at", mcp.Description("Schedule end: stop showing the widget after this moment, format 'YYYY-MM-DD HH:MM:SS'")),
		mcp.WithString("overlay_options_json", mcp.Description("Appearance/behavior config as a JSON object (as produced by the dashboard widget editor): trigger type (card, pill, box, product_card, iframe, chatbot), trigger position, colors, collapsed state, show-on-load/show-on-scroll, delay, and per-device (mobile) overrides. Recent keys: floating-expanded-delay (ms before an expanded widget appears), floating-product-tag (product card element: div, li, span, section, article, aside, p, a), floating-product-visible-when (a CSS selector; the product card shows only when the page matches it, e.g. to target grid vs list view). Unknown keys are rejected by the API with a 422 naming the key. Read an existing widget with get_widget to see the shape before setting this.")),
		mcp.WithString("ab_json", mcp.Description(`A/B test config as a JSON object, or null to remove it: {"enabled": true, "case": "off" | "variants", "split_ratio": 0-100, "starts_at": "YYYY-MM-DD HH:MM:SS", "ends_at": "..."}.
- case "off" (holdout test): split_ratio % of visitors see nothing, the rest see the widget — measures the widget's baseline impact. Variations take no traffic.
- case "variants": split_ratio % is spread evenly over the variations (create_widget_variation), the parent keeps the rest; e.g. 70 with two variations is 35/35/30. null split_ratio splits evenly.
The test runs only while enabled and inside its own starts_at/ends_at window. Compare arms with get_widget_stats.`)),
	), withAuth(tools.CreateWidget))

	s.AddTool(mcp.NewTool(
		"get_widget",
		mcp.WithDescription("Get a single Dynamic Widget."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetWidget))

	s.AddTool(mcp.NewTool(
		"get_widget_stats",
		mcp.WithDescription("Get stat totals for a Dynamic Widget for a date range: per-metric totals (views, starts, ...) for the widget itself, the same per variation, and combined view/start totals across the widget and all its variations. Use this to compare A/B variations."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID"), mcp.Required()),
		mcp.WithString("start", mcp.Description("Start date (YYYY-MM-DD), at most 3 years ago")),
		mcp.WithString("end", mcp.Description("End date (YYYY-MM-DD), not after today")),
		mcp.WithString("device_type", mcp.Description("Filter by device: mobile, desktop, tablet, or n/a (unknown). Omit for all devices.")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetWidgetStats))

	s.AddTool(mcp.NewTool(
		"update_widget",
		mcp.WithDescription("Update an existing Dynamic Widget. Only the fields you pass change; the rest are kept."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID"), mcp.Required()),
		mcp.WithString("public_id", mcp.Description("Content public identifier")),
		mcp.WithString("name", mcp.Description("Widget name")),
		mcp.WithNumber("is_default", mcp.Description("Legacy \"show on all pages\" switch: 0 or 1. The widget script ignores it — for every page, use urls=https://yourdomain.com/* instead.")),
		mcp.WithNumber("is_active", mcp.Description("Enable the widget: 0 or 1")),
		mcp.WithString("urls", mcp.Description("Comma-separated page URL rules where this widget appears. Each is a full URL with a lowercase domain and a path (https://shop.com/, not https://shop.com). End with /* to match the pages under a path: https://shop.com/category/* matches /category/ and everything below it, but not /category itself, so add https://shop.com/category as well to cover the category page. https://shop.com/* covers the whole site, home page included; * works only as a trailing /*, not with a ?query, and a lone * matches nothing. The #fragment is ignored. A URL may be attached to at most 3 widgets.")),
		mcp.WithString("starts_at", mcp.Description("Schedule start: only show the widget from this moment, format 'YYYY-MM-DD HH:MM:SS'")),
		mcp.WithString("ends_at", mcp.Description("Schedule end: stop showing the widget after this moment, format 'YYYY-MM-DD HH:MM:SS'")),
		mcp.WithString("overlay_options_json", mcp.Description("Appearance/behavior config as a JSON object (as produced by the dashboard widget editor): trigger type (card, pill, box, product_card, iframe, chatbot), trigger position, colors, collapsed state, show-on-load/show-on-scroll, delay, and per-device (mobile) overrides. Recent keys: floating-expanded-delay (ms before an expanded widget appears), floating-product-tag (product card element: div, li, span, section, article, aside, p, a), floating-product-visible-when (a CSS selector; the product card shows only when the page matches it, e.g. to target grid vs list view). Unknown keys are rejected by the API with a 422 naming the key. Read the widget with get_widget first and send back the modified object; if the 422 names an unknown key the SDK has since dropped, remove it and resend.")),
		mcp.WithString("ab_json", mcp.Description(`A/B test config as a JSON object, or null to remove it: {"enabled": true, "case": "off" | "variants", "split_ratio": 0-100, "starts_at": "YYYY-MM-DD HH:MM:SS", "ends_at": "..."}.
- case "off" (holdout test): split_ratio % of visitors see nothing, the rest see the widget — measures the widget's baseline impact. Variations take no traffic.
- case "variants": split_ratio % is spread evenly over the variations (create_widget_variation), the parent keeps the rest; e.g. 70 with two variations is 35/35/30. null split_ratio splits evenly.
The test runs only while enabled and inside its own starts_at/ends_at window. Compare arms with get_widget_stats.`)),
	), withAuth(tools.UpdateWidget))

	s.AddTool(mcp.NewTool(
		"delete_widget",
		mcp.WithDescription("Delete an existing dynamic widget."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteWidget))

	s.AddTool(mcp.NewTool(
		"create_widget_variation",
		mcp.WithDescription("Add a variation to a dynamic widget — an alternative content (and look) for the same widget slot, used as an A/B test arm. It takes no traffic until the parent widget has ab_json {\"enabled\": true, \"case\": \"variants\"} (set with update_widget). The parent widget keeps its own content as the control."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID of the parent widget"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Name for the variation"), mcp.Required()),
		mcp.WithString("public_id", mcp.Description("public_id of the content this variation shows"), mcp.Required()),
		mcp.WithNumber("is_active", mcp.Description("Enable the variation: 0 or 1 (default 1)")),
		mcp.WithString("overlay_options_json", mcp.Description("Overlay options as a JSON object; defaults to the parent widget's")),
	), withAuth(tools.CreateWidgetVariation))

	s.AddTool(mcp.NewTool(
		"delete_widget_variation",
		mcp.WithDescription("Remove a variation from a dynamic widget. The parent widget and its default content are untouched."),
		mcp.WithNumber("widget_id", mcp.Description("Widget ID of the parent widget"), mcp.Required()),
		mcp.WithNumber("variation_id", mcp.Description("Widget ID of the variation, from get_widget"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteWidgetVariation))

	// ── Settings ──────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"update_settings",
		mcp.WithDescription("Update your account's username, email, or profile photo."),
		mcp.WithString("username", mcp.Description("New unique username")),
		mcp.WithString("email", mcp.Description("New email address (requires re-verification)")),
		mcp.WithString("photo", mcp.Description("Profile photo file path")),
	), withAuth(tools.UpdateSettings))

	s.AddTool(mcp.NewTool(
		"update_password",
		mcp.WithDescription("Change your account password."),
		mcp.WithString("password", mcp.Description("Current password"), mcp.Required()),
		mcp.WithString("new_password", mcp.Description("New password"), mcp.Required()),
		mcp.WithString("new_password_confirmation", mcp.Description("New password confirmation"), mcp.Required()),
	), withAuth(tools.UpdatePassword))

	s.AddTool(mcp.NewTool(
		"resend_verification",
		mcp.WithDescription("Resend the account email verification link."),
	), withAuth(tools.ResendVerification))

	s.AddTool(mcp.NewTool(
		"accept_terms",
		mcp.WithDescription("Accept the Poltio terms and conditions for the current account."),
	), withAuth(tools.AcceptTerms))

	s.AddTool(mcp.NewTool(
		"setup_two_factor",
		mcp.WithDescription("Begin two-factor authentication setup. Returns a base64 QR code image to scan with an authenticator app."),
	), withAuth(tools.SetupTwoFactor))

	s.AddTool(mcp.NewTool(
		"verify_two_factor",
		mcp.WithDescription("Confirm 2FA setup with a TOTP verification code. Returns recovery codes on success."),
		mcp.WithString("verification", mcp.Description("6-digit TOTP code from your authenticator app"), mcp.Required()),
	), withAuth(tools.VerifyTwoFactor))

	s.AddTool(mcp.NewTool(
		"disable_two_factor",
		mcp.WithDescription("Disable two-factor authentication on the current account. Requires a TOTP verification code."),
		mcp.WithString("verification", mcp.Description("6-digit TOTP code from your authenticator app"), mcp.Required()),
		destructive(),
	), withAuth(tools.DisableTwoFactor))

	s.AddTool(mcp.NewTool(
		"reset_two_factor_recovery_codes",
		mcp.WithDescription("Regenerate 2FA recovery codes. Existing codes are invalidated. Requires a TOTP verification code."),
		mcp.WithString("verification", mcp.Description("6-digit TOTP code from your authenticator app"), mcp.Required()),
	), withAuth(tools.ResetTwoFactorRecoveryCodes))

	s.AddTool(mcp.NewTool(
		"list_conversion_settings",
		mcp.WithDescription("List the checkout/success page URLs registered for conversion tracking. When a user who interacted with a Poltio widget later lands on one of these pages, Poltio attributes a conversion — letting you measure widget-driven sales/sign-ups."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListConversionSettings))

	s.AddTool(mcp.NewTool(
		"create_conversion_setting",
		mcp.WithDescription("Register a checkout/order-success page URL so Poltio can count it as a conversion when reached by users who engaged with a widget. Add the same success page your site shows after a purchase or sign-up."),
		mcp.WithString("url", mcp.Description("The checkout/order-success page URL on your site, e.g. https://shop.example.com/order/complete. Use ^ as a wildcard matching any single path segment, e.g. https://shop.example.com/^/order/^; without ^ the URL must match exactly."), mcp.Required()),
		mcp.WithNumber("catch_all", mcp.Description("If 1, count every visit to this URL as a conversion; if 0, only count visits attributable to a prior widget interaction. Default: 1.")),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateConversionSetting))

	s.AddTool(mcp.NewTool(
		"update_conversion_setting",
		mcp.WithDescription("Update a registered conversion success URL."),
		mcp.WithNumber("conversion_setting_id", mcp.Description("Conversion setting ID"), mcp.Required()),
		mcp.WithString("url", mcp.Description("New checkout/order-success page URL, e.g. https://shop.example.com/order/complete. Use ^ as a wildcard matching any single path segment.")),
		mcp.WithNumber("catch_all", mcp.Description("If 1, count every visit to this URL as a conversion; if 0, only those attributable to a widget interaction.")),
	), withAuth(tools.UpdateConversionSetting))

	s.AddTool(mcp.NewTool(
		"delete_conversion_setting",
		mcp.WithDescription("Delete a conversion tracking URL."),
		mcp.WithNumber("conversion_setting_id", mcp.Description("Conversion setting ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteConversionSetting))

	// ── Organizations ─────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"list_organizations",
		mcp.WithDescription("List Poltio organizations the current user belongs to, including their role in each."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListOrganizations))

	s.AddTool(mcp.NewTool(
		"create_organization",
		mcp.WithDescription("Create a new organization owned by the current user. It starts a trial when the user is still eligible; the response includes the new organization and its subscription summary. Use switch_organization to work in it."),
		mcp.WithString("name", mcp.Description("Organization name (unique across Poltio)"), mcp.Required()),
	), withAuth(tools.CreateOrganization))

	s.AddTool(mcp.NewTool(
		"switch_organization",
		mcp.WithDescription("Switch the active organization. All later tool calls act in it. The ID must be one of the user's organizations from list_organizations. Tell the user which organization is now active."),
		mcp.WithNumber("id", mcp.Description("Organization ID (from list_organizations)"), mcp.Required()),
	), withAuth(tools.SwitchOrganization))

	s.AddTool(mcp.NewTool(
		"get_organization",
		mcp.WithDescription("Get an organization's details including members and pending invites."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetOrganization))

	s.AddTool(mcp.NewTool(
		"update_organization",
		mcp.WithDescription("Update an organization's name."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("New organization name"), mcp.Required()),
	), withAuth(tools.UpdateOrganization))

	s.AddTool(mcp.NewTool(
		"invite_org_member",
		mcp.WithDescription("Invite a new member to an organization via email."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithString("email", mcp.Description("Email address of the user to invite"), mcp.Required()),
		mcp.WithString("role", mcp.Description("Role to assign: admin, user, or viewer. (The 'owner' role exists but cannot be assigned.)"), mcp.Required()),
	), withAuth(tools.InviteOrgMember))

	s.AddTool(mcp.NewTool(
		"join_organization",
		mcp.WithDescription("Join an organization using an invite token from an invitation email."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithString("token", mcp.Description("Invite token from the invitation email"), mcp.Required()),
	), withAuth(tools.JoinOrganization))

	s.AddTool(mcp.NewTool(
		"leave_organization",
		mcp.WithDescription("Leave an organization (cannot be used by the owner)."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		destructive(),
	), withAuth(tools.LeaveOrganization))

	s.AddTool(mcp.NewTool(
		"cancel_org_invite",
		mcp.WithDescription("Cancel a pending organization invitation by email."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithString("email", mcp.Description("Email of the pending invite to cancel"), mcp.Required()),
		destructive(),
	), withAuth(tools.CancelOrgInvite))

	s.AddTool(mcp.NewTool(
		"remove_org_member",
		mcp.WithDescription("Remove a member from an organization."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithNumber("user_id", mcp.Description("User ID of the member to remove"), mcp.Required()),
		destructive(),
	), withAuth(tools.RemoveOrgMember))

	s.AddTool(mcp.NewTool(
		"update_org_member",
		mcp.WithDescription("Update a member's role in an organization."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithNumber("user_id", mcp.Description("User ID of the member"), mcp.Required()),
		mcp.WithString("role", mcp.Description("New role: admin, user, or viewer. (The 'owner' role exists but cannot be assigned.)"), mcp.Required()),
	), withAuth(tools.UpdateOrgMember))

	s.AddTool(mcp.NewTool(
		"list_ip_rules",
		mcp.WithDescription("List the IP access rules of an organization."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListIPRules))

	s.AddTool(mcp.NewTool(
		"create_ip_rule",
		mcp.WithDescription("Create an IP access rule for an organization, allowing or blocking IP addresses or IPv4 CIDR blocks."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Rule name, e.g. 'Office Network & VPN'")),
		mcp.WithString("allowed_json", mcp.Description(`JSON array of allowed IPs or IPv4 CIDR blocks, e.g. ["192.168.1.0/24"]`)),
		mcp.WithString("blocked_json", mcp.Description(`JSON array of blocked IPs or IPv4 CIDR blocks, e.g. ["203.0.113.50"]`)),
	), withAuth(tools.CreateIPRule))

	s.AddTool(mcp.NewTool(
		"update_ip_rule",
		mcp.WithDescription("Update an existing IP access rule of an organization."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithNumber("ip_rule_id", mcp.Description("IP rule ID (from list_ip_rules)"), mcp.Required()),
		mcp.WithString("name", mcp.Description("Rule name, e.g. 'Office Network & VPN'")),
		mcp.WithString("allowed_json", mcp.Description(`JSON array of allowed IPs or IPv4 CIDR blocks, e.g. ["192.168.1.0/24"]`)),
		mcp.WithString("blocked_json", mcp.Description(`JSON array of blocked IPs or IPv4 CIDR blocks, e.g. ["203.0.113.50"]`)),
	), withAuth(tools.UpdateIPRule))

	s.AddTool(mcp.NewTool(
		"delete_ip_rule",
		mcp.WithDescription("Delete an IP access rule from an organization."),
		mcp.WithNumber("organization_id", mcp.Description("Organization ID"), mcp.Required()),
		mcp.WithNumber("ip_rule_id", mcp.Description("IP rule ID (from list_ip_rules)"), mcp.Required()),
		destructive(),
	), withAuth(tools.DeleteIPRule))

	// ── Misc ──────────────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"search_playground",
		mcp.WithDescription("Test search queries and filters against a searchable content item."),
		mcp.WithNumber("content_id", mcp.Description("Content integer ID")),
		mcp.WithString("public_id", mcp.Description("Content public_id (use when content_id is unknown)")),
		mcp.WithString("query_json", mcp.Description(`JSON array of search terms, e.g. ["red shoes","running"]`)),
		mcp.WithString("filter_json", mcp.Description(`JSON array of filter expressions, e.g. ["price: [10...100]"]`)),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.SearchPlayground))

	s.AddTool(mcp.NewTool(
		"check_snippet_page",
		mcp.WithDescription("Check if a page URL has the Poltio snippet active and receiving requests in the last 24 hours."),
		mcp.WithString("url", mcp.Description("Fully qualified page URL to check"), mcp.Required()),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.CheckSnippetPage))

	s.AddTool(mcp.NewTool(
		"create_short_link",
		mcp.WithDescription("Create a polt.io shortened URL from any long URL."),
		mcp.WithString("url", mcp.Description("Fully qualified URL to shorten"), mcp.Required()),
		mcp.WithDestructiveHintAnnotation(false),
	), withAuth(tools.CreateShortLink))

	// ── Subscription ──────────────────────────────────────────────────────────
	s.AddTool(mcp.NewTool(
		"get_subscription",
		mcp.WithDescription("Get the active organization's plan: whether it has a subscription, status (active, trialing, cancelled, expired, ...), trial/renewal/end dates, days left, tier, and whether the current user can manage billing. When billed_by_shopify is true the plan is billed through the Shopify app: changes happen at shopify_plans_url, not in Poltio. Many write tools answer 402 subscription_required when the plan has lapsed — check this first."),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.GetSubscription))

	s.AddTool(mcp.NewTool(
		"list_subscription_tiers",
		mcp.WithDescription("List the available subscription tiers, their prices and features. There is no self-checkout: upgrades go through sales (the response's contact_sales.url)."),
		mcp.WithString("currency", mcp.Description("Price currency: USD (default) or EUR")),
		mcp.WithReadOnlyHintAnnotation(true),
	), withAuth(tools.ListSubscriptionTiers))

	// ── Docs ──────────────────────────────────────────────────────────────────
	// No withAuth: the docs are public, and in HTTP mode /mcp is already behind OAuth.
	s.AddTool(mcp.NewTool(
		"get_docs",
		mcp.WithDescription("Read Poltio's documentation. Without page, returns the index: every docs page with a one-line summary and its link. With page, returns that page as markdown. Use it to suggest Poltio features that fit what the user is doing, to answer embedding, SDK, integration and API questions, and to answer privacy, GDPR, cookie, retention, hosting and AI-use questions from Poltio's published statements rather than from memory."),
		mcp.WithString("page", mcp.Description(`Docs route from the index, e.g. "privacy", "cookies", "webhooks", "conversion" or "widget/howto". A link copied from the index also works. Omit to get the index.`)),
		mcp.WithReadOnlyHintAnnotation(true),
	), tools.GetDocs(tools.DocsBaseURL))

	if port != "" {
		httpServer := server.NewStreamableHTTPServer(
			s,
			server.WithEndpointPath("/mcp"),
			server.WithStreamableHTTPCORS(server.WithCORSAllowedOrigins("*")),
			server.WithHTTPContextFunc(withBearer),
			// No server-initiated notifications are ever sent, so the standalone
			// GET SSE stream would stay open in silence until the front end cuts
			// it — Go-SDK clients then fail with "exceeded 5 retries without
			// progress". 405 per spec tells them not to open it at all.
			server.WithDisableStreaming(true),
			// Without a TTL the sweeper never runs and session state is kept for
			// the life of the process. Clients do not always send the DELETE that
			// releases it — a dropped connection skips it, and so does a client
			// whose token expired, since that DELETE is answered with a 401.
			//
			// A day rather than minutes: idle is measured from the last request,
			// and the heartbeat that would also refresh an open SSE stream is off
			// by default in mcp-go. A short TTL would therefore expire a session
			// the user still has open. This only reclaims genuinely abandoned
			// ones, which is all that was leaking.
			server.WithSessionIdleTTL(24*time.Hour),
		)
		// HTTP mode only: a stdio user's own SENTRY_DSN must not receive our events.
		if err := initSentry(version); err != nil {
			log.Printf("sentry: %v", err)
		}
		log.Printf("poltio-mcp-server listening on :%s/mcp (api %s, resource %s)",
			port, client.BaseURL(), publicURL())
		if err := http.ListenAndServe(":"+port, oauthHandler(httpServer)); err != nil {
			sentry.CaptureException(err)
			sentry.Flush(2 * time.Second)
			fmt.Fprintf(os.Stderr, "server error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := server.ServeStdio(s); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
}
