# Records docs/assets/demo.gif with https://github.com/charmbracelet/vhs:
#   docker run --rm -v "$PWD":/vhs ghcr.io/charmbracelet/vhs demo.tape
# Run it from a folder holding this file, an isess binary, and a config.toml
# whose db_path points at the index to show (the original used a copy with
# only this repository's own sessions).

Output demo.gif
Output demo.mp4

Set Shell "bash"
Set FontSize 15
Set Width 1300
Set Height 540
Set Padding 18
Set TypingSpeed 45ms
Set Theme "Catppuccin Mocha"
Env ISESS_CONFIG "/vhs/config.toml"
Env PATH "/vhs:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
Env PS1 "$ "

Hide
Type "clear" Enter
Show

Type "# Sessions from Claude Code, Codex and Antigravity, in one index" Sleep 600ms Enter
Type "isess list -n 6" Sleep 400ms Enter
Sleep 3.5s

Type "isess search keychain -n 3" Sleep 400ms Enter
Sleep 5s

Type "clear" Enter
Type "# What happened in that S3 session? First request and final answer:" Sleep 600ms Enter
Type "isess show 8b9ca7d8 --summary | head -13" Sleep 400ms Enter
Sleep 7s
