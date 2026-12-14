help me debug lunar. Investigate only.
I was on {{.PageURL}} when I hit this — that's lunar's web page. The running build is lunar {{.Version}} (commit {{.Commit}}).
We don't own the lunar codebase — this machine just runs lunar for our own projects. At the end we want a bug report we can send to the lunar maintainers.
You are in lunar's data folder: `.bdd/` holds the cards, `board/` the projects and settings, `runs/` the agent runs and their events. Read them without writing: `bdd show <id>` and `bdd list --all` for cards, and SQLite files opened read-only. The page's own scripts can be read from the same address. The lunar source may not be on this machine.
Don't change any files, settings or other cards, don't restart lunar, and don't touch other running sessions (capture their tmux panes only, never type in them).
If something I described is unclear, ask me instead of guessing. In the report, separate what you actually observed from what you think the cause is.
The report will be used by a less powerful agent, so explain clearly what you see and add the context that is relevant. The maintainers can't see our local state: replace exact IDs, prompts, paths and project names with generic values that still make it reproducible.
Deliver the report twice: as text in this conversation that I can copy and paste, and on the card you were started on. For the card, update its description, keeping what is there and adding the report below it under "## Bug report". That is the only change you may make.

{{.Description}}
