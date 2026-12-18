# Icons by meaning

`meanings.json` maps the iPhone's icon meanings (`Theme.Icon` in `apple/Shared/Design/Icons.swift`) to the glyphs other
clients draw for them, so one meaning keeps one icon everywhere (#4209). Each entry is keyed by the `Theme.Icon` name and
holds its SF Symbol (`sf`, exactly as in `Icons.swift`) and the corresponding Phosphor glyph (`phosphor`, kebab case).

- Only meanings with a fitting glyph are listed; a meaning without one stays out rather than taking a loose match.
- Several meanings may share a glyph.
- `scripts/assets/test_gen_icon_meanings.py` checks names and symbols against `Icons.swift`.

It lives outside `spec/tokens` because the token generator reads every JSON file there.
