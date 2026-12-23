## ElevenLabs web CLI v0.2.0

the login is now kept by one [galleton](https://github.com/Microck/galleton) that all your CLIs share, instead of a private copy for each of them. it's downloaded once, on the first login, and checked against a pinned checksum. if you already have it, nothing is downloaded.

a login from 0.1.x moves over by itself with the first command that needs it. nobody has to log in again.

- `elevenlabs auth service install`, `remove` and `status` act on the shared service, so `remove` turns background renewal off for the other CLIs too.
- a login with another application key no longer affects your other profiles.
- `--help`, `auth status` and `auth logout` stay offline on a machine without a login.

```sh
npm install -g elevenlabs-web-cli
brew install --cask Microck/tap/elevenlabs
scoop install microck/elevenlabs
paru -S elevenlabs-web-cli-bin
```

Add the Scoop bucket first with `scoop bucket add microck https://github.com/Microck/scoop-bucket`. npm needs Node 22+ and enabled install scripts.

tested against a fake server with the real engine, including a move from a 0.1.1 login, not against a live ElevenLabs account.
