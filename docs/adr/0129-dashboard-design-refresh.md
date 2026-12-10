---
status: accepted
---

# Dashboard design refresh: refreshed Drizzle tokens, white cards, underline nav, two radii and a 14-day sparkline

## Context

ADR 0079 gave the dashboard its look from the design handoff: `tokens.css` copied unchanged, glass on the top bar and the hero balance card over a pink and lilac gradient wash, and section titles in a filled header band with an icon chip. A later design prototype, and its notes, refine that look for all three apps. For Drizzle they ask for:

- a white balance card with a hairline and a 14-day sparkline in place of the wash and the glass;
- underline navigation, with pink only for the logo and the active underline;
- a droplet in a dark tile in place of the pink dot;
- Add funds in purple with a ghost secondary beside it, and cents drawn smaller and muted;
- one surface style, tighter tables, one button height, one focus ring.

The dashboard's CSP is unchanged: `default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'`. There is no `img-src`, so an image file, a CSS `url()` image or a `data:` URI is refused, and no `style` attribute or inline script is allowed. Every page control, route, `id`, htmx swap target and poll, and every selector the unit tests and Playwright specs use, had to stay.

## Considered Options

For the tokens:

1. **Hand-edit the Drizzle block of the repo's `tokens.css` (chosen).** This repo has no `tokens.json` and no generator. Only the `:root, :root[data-theme="drizzle"]` block and the header comment change; the shared palette and the Allowance and Shop blocks stay as the handoff wrote them. The tokens `style.css` no longer reads (`--veil*`, `--well`, `--glass*`, `--accent-soft`) are deleted from the Drizzle block. New ones are added: `--edge` (ghost-button and input border), `--hover`, `--track` (the segmented track), `--warning-bg` (the hold row) and `--highlight-hover`.
2. Update the handoff's `tokens.json` and regenerate. Rejected for this change: the generator and the JSON live outside this repo, and the other two apps restyle in their own repos.

For the droplet mark:

1. **CSS pseudo-elements on `.wordmark` (chosen).** `::before` is a 24px ink tile with an 8px radius; `::after` is a pink square with `border-radius: 50% 0 50% 50%`, turned 45 degrees over it. The wordmark markup is unchanged, and the ops "Drizzle ops" wordmark gets the mark too.
2. An SVG file or a `data:` URI. Rejected: the CSP has no `img-src`.
3. Inline `<svg>` in the layout. Rejected: it changes markup on every page for something CSS draws.

For radii:

1. **Two radii: 8px for controls (buttons, inputs, the segmented track, its segments) and 12px for surfaces (panels, the hero card, shelf cards, the auth card, popovers) (chosen).** Chips stay pills and the `i` control is round. The plan said "one radius", but the prototype draws 8px controls and 12px surfaces, and the prototype is the source for this restyle.
2. One radius everywhere. Rejected: it does not match the prototype.

For the sparkline's series:

1. **The main account's posted balance at the end of each of the last 14 days in the viewer's zone (chosen).** It walks back from the account's posted balance, taking off each posting made at or after the next local midnight, so it needs one read of the last 14 days of postings and no new endpoint. It is labelled as the main balance, never Available: there is no history of holds.
2. Available over time. Rejected: no hold history exists to draw it from.
3. A new accounts-api endpoint for daily balances. Rejected: this change adds no endpoint.

## Decision

- **Tokens:** the Drizzle block takes the prototype's values (`--bg #f7f7fa`, white surfaces, hairline `--line #e6e6ee`, ink `#14111f`, purple `--highlight` and `--focus #4a33c4`, pink `--accent #b8105c` for the logo and the active nav underline only) and the new tokens above. `style.css`'s own `:root` keeps only `--quiet-ground`, the frozen card's ground.
- **Removed:** the glass (`backdrop-filter`) on the top bar and the hero, the gradient wash, the `.hero-glass` wrapper, header-band fills, and the icon chip: `band(icon, title, meta)` becomes `band(title, meta)` and the `icon` templ goes. Colour transitions go too.
- **Shapes and type:** a white 60px top bar with a hairline and full-height underline nav links; panels with one surface, one 1px hairline and one soft shadow; panel headers with no fill; 12px rows with a quiet hover; 12px muted column headers with no fill; right-aligned tabular amounts; one 40px button height with 24px padding; 40px inputs with an `--edge` border; one focus ring (`2px solid var(--focus)`, offset 2px). Page titles are 28px, section titles 15px semibold, the hero figure 60px with its cents in a 32px muted `<small>`.
- **Buttons:** `.btn-accent` keeps its name and becomes the purple primary. `.btn-quiet` (and `.btn-well`, the Move back button) becomes the ghost secondary: transparent, a 1px `--edge` border, ink text.
- **Move money ghost link:** the Add funds form gains `<a id="move-money-link" class="btn btn-quiet" href="/sub-accounts">Move money</a>` beside its button. It is a link, so the page still has exactly one button named Add funds, and the move panel stays on Sub-accounts.
- **Sparkline:** inside `#hero`, so the 2-second poll redraws it. The account page makes one extra activity read per render and per poll, `from=` local midnight 13 days back, separate from the range read, so the range keeps its exact `from=`. The line is drawn in integer arithmetic as an inline `<svg role="img">` with a `polyline` and a `polygon`, coloured from the stylesheet. It is omitted, and the page still renders, when the read fails (a refused session still ends the page) or when the 14 days hold more postings than one page: a line from part of them would be wrong.

This supersedes the parts of ADR 0079 that say glass goes on the top bar and the hero card, that section titles sit in a header band with an icon chip, and that `tokens.css` is copied unchanged from the handoff. The rest of 0079 stands: self-hosted Inter and JetBrains Mono, a small stylesheet on the tokens, plain-text status, money colours and signs, tabular figures.

## Consequences

- No new endpoint, script, image, dependency or CSP change. Class names, `id`s and swap targets are unchanged, so the htmx swaps and the Playwright specs keep their selectors.
- The Drizzle block of `tokens.css` no longer matches the handoff's `tokens.json`; that file was not updated.
- The account page reads accounts-api once more per poll. A busy account (more than 200 postings in 14 days) shows no line.
- The sparkline misses a clearing posting whose business date is before the window but which was made inside it, the same caveat as the activity range.
- An account read and the sparkline read moments apart can disagree by one posting in flight; the next poll corrects it.
