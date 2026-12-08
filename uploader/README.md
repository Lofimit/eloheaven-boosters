# EloHeaven Uploader

Small Windows app that reads the account currently logged into League of Legends
and uploads it to EloHeaven: owned champions, BE/RP, level, icon, placements,
permanent/temporary bans and ranked locks (e.g. "play N normal games first").

**Use:** log into the account, wait for the League home screen, double-click
`EloHeavenUploader.exe`. First run asks for your client key (website → Settings →
Desktop client). It shows "Uploaded successfully!" (plus any warnings); press OK and it closes.

- Staff keys can upload any account on the site; members can only upload the account they have claimed.
- The key and server are saved in `%APPDATA%\EloHeaven\uploader.json` (edit `server` there to point at another site).
- Data is read only from the local Riot Client / League Client APIs on 127.0.0.1.

**Build** (from any OS with Go 1.24+):

    GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-H windowsgui -s -w" -o EloHeavenUploader.exe .
