.PHONY: build web test release docker
MICROSOFT_LDFLAGS = -X github.com/yuudi/mailslot/server/internal/mail.microsoftClientID=$$MAILSLOT_MICROSOFT_CLIENT_ID

build: web
	cd server && CGO_ENABLED=0 go build -trimpath -ldflags="$(MICROSOFT_LDFLAGS)" -o ../build/mailslot .

web:
	cd web && npm ci && npm run build

test: web
	cd server && umask 077 && go vet ./... && go test -race ./...

release: web
	@set -e; for arch in amd64 arm64; do \
		name=mailslot-linux-$$arch; \
		mkdir -p build/$$name; \
		(cd server && CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags="-s -w $(MICROSOFT_LDFLAGS)" -o ../build/$$name/mailslot .); \
		cp LICENSE .env.example docs/deployment.md build/$$name/; \
		tar -czf build/$$name.tar.gz -C build $$name; \
	done
	cd build && sha256sum mailslot-linux-*.tar.gz > SHA256SUMS

docker:
	docker build --build-arg MAILSLOT_MICROSOFT_CLIENT_ID -t mailslot:local .
