ifeq ($(OS),Windows_NT)
SHELL := pwsh.exe
.SHELLFLAGS := -NoProfile -Command
endif

.PHONY: dev dev-on-mac publish-stable

dev:
	taskkill /F /IM "Copilot Chat.exe" 2>$$null; exit 0
	Remove-Item -Recurse -Force ./dist/ -ErrorAction SilentlyContinue
	go tool mygo build -skip-installer
	Copy-Item -Force -Path "./dist/windows-*/Copilot Chat.exe" -Destination "$$env:LOCALAPPDATA\Programs\Copilot Chat\Copilot Chat.exe"
	Start-Process -FilePath "$$env:LOCALAPPDATA\Programs\Copilot Chat\Copilot Chat.exe"

dev-on-mac:
	go tool mygo build -skip-dmg
	open "./dist/darwin-$$(go env GOHOSTARCH)/Copilot Chat.app"

publish-stable:
	$(if $(filter main,$(shell git branch --show-current)),,$(error publish-stable requires the main branch))
	gh auth switch --hostname github.com --user fondoger
	git pull --rebase --no-autostash origin main && git push origin main && gh workflow run release.yml --repo fondoger/copilotchat --ref main -f channel=stable
