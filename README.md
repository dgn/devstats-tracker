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
