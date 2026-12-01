SHELL := sh
REPOS := \
	farion1231/cc-switch \
	tanbiralam/claude-code \
	openai/codex \
	yetone/magpie \
	anomalyco/opencode \
	earendil-works/pi

.PHONY: pull-dependencies
pull-dependencies:
	@set -eu; \
	for repo in $(REPOS); do \
		dir=$${repo##*/}; \
		if [ -e "$$dir/.git" ]; then \
			dirty=$$(git -C "$$dir" status --porcelain --untracked-files=no); \
			if [ -n "$$dirty" ]; then \
				printf 'Cannot sync %s: tracked files have local changes.\n' "$$dir" >&2; \
				exit 1; \
			fi; \
			git -C "$$dir" fetch --depth=1 --no-tags --no-recurse-submodules origin HEAD; \
			git -C "$$dir" checkout --quiet --detach --no-overwrite-ignore FETCH_HEAD; \
		else \
			git clone --depth=1 --single-branch --no-tags "https://github.com/$$repo.git" "$$dir"; \
		fi; \
	done