![Badges showing 10 green, 5 yellow, 1 orange and 0 red](docs/badge-colors.png)

# devstats-tracker

devstats-tracker is a small StatusNotifier application that shows you your upstream
contributions, tailored to projects that use devstats for counting contributions. It's
meant as a little nudge to remind you to triage issues and review PRs.

## Requirements

- `gh` CLI, authenticated
- a Linux desktop environment that shows StatusNotifier icons

## Install

```sh
make install
mkdir -p ~/.config/devstats-tracker
cp dist/config.example.yaml ~/.config/devstats-tracker/config.yaml
systemctl --user enable --now devstats-tracker.service
```

The binary is copied to `~/.local/bin`, the unit to `~/.config/systemd/user`.
`make uninstall` removes everything except the config.

## Config

The default config works out of the box for Istio maintainers, but it should work for
any open source project that hosts code on GitHub.

You can change which repositories & branches to scan, which events to count, the
background colors and the contribution thresholds for each of them. Check out
[`dist/config.example.yaml`](./dist/config.example.yaml) to see all options.

## Differences from DevStats

The count can differ from what DevStats reports for the same day:

- **Bot-merged commits.** DevStats credits a commit to whoever pushed it. When a bot
  merges your PR and DevStats records that push, the bot gets the contribution;
  when it misses the push, it credits you. Which one happens can't be seen from
  GitHub's API, so the tracker always credits you and may count one or two more
  than DevStats on days your PRs were merged by a bot.
- **Timing.** DevStats syncs a few times a day and may still change a day's numbers
  for a day or two afterwards, as it backfills pushes it received late.
