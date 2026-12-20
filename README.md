# Aura

Paste a YouTube Music album link, and the album lands in your library, tagged.

I keep my music library tagged with [beets](https://beets.io) and listen to it through [Navidrome](https://www.navidrome.org). Adding an album meant opening an SSH session, running a download script, and answering beets' questions in a terminal. I wanted to do all of that from my phone, so I made this.

- **Queue it from anywhere.** Search for an album or paste a link. Aura downloads it with [yt-dlp](https://github.com/yt-dlp/yt-dlp) and hands it to `beet import`.
- **Beets asks, you tap.** When the import has a question, your phone gets a notification, and the answers are buttons.

It's a web app you host yourself, for one person: one password, one Go binary with the interface built in, and one JSON file. There's no Docker and no database. It runs next to yt-dlp and beets on any Linux server, `amd64` or `arm64`, and a Raspberry Pi is enough. Use it in a desktop browser, or add it to your phone's home screen.

![An album waiting for an answer: the queue on the left, beets' candidates as buttons, and the log below](assets/screenshot.png)

## Start here

1. Log in and type an album name into the box at the top, then press **Add** on the right result. Or paste a YouTube Music album link.
2. The album shows up under **Now** or **Up next**. Open it to follow the download and read the log.
3. When beets isn't sure about a match, the album says **Waiting for your answer**. Pick a candidate or press one of the buttons.
4. When it says **Done**, the album is in your library, wherever your beets config puts it.
5. Open **Settings** and turn on notifications for the device, so you don't have to watch it.

## What's inside

| Part | What it does |
| --- | --- |
| Search | Finds albums, singles and EPs on YouTube Music, with covers. Pasted links work too. |
| Queue | One album at a time, in order. Raise or lower an album's priority, remove it, cancel the running one, or retry one that failed. |
| Progress and log | A progress bar across the whole album while it downloads, and the full yt-dlp and beets output for every job. |
| Answers | Each question beets asks is turned into buttons: the numbered candidates, the menu options, or a text field. |
| Terminal | The real `beet import` session, in the browser, for anything the buttons don't cover. |
| Notifications | When beets needs an answer and when a job ends. Web Push to the home-screen app, or any [ntfy](https://ntfy.sh)-compatible topic, or both. |
| Settings | The yt-dlp and deno versions with a button to update them, the YouTube cookie file with **Test** and **Replace**, and free disk space. |

## Good to know

- Your beets config needs `import.move: yes`. An album only counts as done when no audio files are left in the download folder.
- A failed import keeps its files in the inbox, so you can import them by hand. **Retry** deletes them and starts over.
- Logs live in memory, and a restart marks the running job as failed. Retry it.
- Search uses YouTube Music's own web API, which can change. Pasted links keep working.
- If a new beets version words a question differently, the buttons may not appear. Aura still notifies you after five quiet minutes, and the terminal always works.
- Whoever knows the password can type into a terminal on your server. Keep it on a private network or behind HTTPS.

## Run it yourself

You need a Linux server with [yt-dlp](https://github.com/yt-dlp/yt-dlp) (and `ffmpeg`), [deno](https://deno.com) and [beets](https://beets.io) set up for your library, and [Go](https://go.dev/dl/) 1.22 or newer on your computer.

```sh
git clone https://github.com/aable0/aura.git && cd aura
AURA_PASSWORD=changeme go run .                  # try it first: http://localhost:8787

./scripts/cross-build.sh                         # for the server: linux/arm64, or GOARCH=amd64
ssh user@server 'mkdir -p /opt/aura'
scp aura-linux-arm64 user@server:/opt/aura/aura
scp -r deploy scripts web user@server:/opt/aura/
```

Then on the server, as the user Aura should run as:

```sh
cd /opt/aura
cp deploy/aura.env.example deploy/aura.env       # set AURA_PASSWORD, AURA_DATA and AURA_INBOX
./scripts/install-systemd.sh                     # installs and starts the service, asks for sudo
```

Aura is now at `http://<server>:8787`. The settings that matter in `deploy/aura.env` (the file explains every one):

| Variable | What to put there |
| --- | --- |
| `AURA_PASSWORD` | Your password. Aura won't start without it. |
| `AURA_DATA` | A folder for `jobs.json` and the notification keys. Everything Aura keeps is in here. |
| `AURA_INBOX` | The folder albums are downloaded into before beets moves them into your library. |
| `AURA_SESSION_SECRET` | At least 16 random bytes: `openssl rand -hex 32`. Without it you're logged out at every restart. |

Plain HTTP is fine on a private network or a VPN. For anything else, and for notifications (on an iPhone they also need Share → Add to Home Screen), put an HTTPS reverse proxy in front. With [Caddy](https://caddyserver.com/):

```caddyfile
aura.example.com {
	reverse_proxy 127.0.0.1:8787
}
```

To update, copy `deploy/deploy.env.example` to `deploy/deploy.env`, fill in your server, and run `./scripts/deploy.sh`. It builds, copies the binary and `web/` over SSH, and restarts the service.

## Credits and licence

I designed Aura and use it for my own library. Most of the code was written with [Claude Code](https://claude.com/claude-code); [`AGENTS.md`](AGENTS.md) describes how it fits together.

It's released under the [MIT](LICENSE) licence. The terminal is [xterm.js](https://xtermjs.org) (MIT), and the log and terminal font, [IBM Plex Mono](https://github.com/IBM/plex), is under the SIL Open Font License 1.1. Both licences are in `web/static/`.
