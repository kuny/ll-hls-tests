GO_IMAGE := golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28

.PHONY: up down logs test test-local smoke ps

up:      ## Compose 起動（ビルド込み）
	docker compose up -d --build

down:    ## Compose 停止
	docker compose down

logs:    ## ログ追跡
	docker compose logs -f

ps:      ## コンテナとliveserver内のプロセス
	docker compose ps
	-docker compose exec liveserver ps -eo pid,ppid,stat,etime,pcpu,rss,args

test:    ## Go 単体テスト（-race）を固定バージョンの Go コンテナで実行
	docker run --rm -v "$(CURDIR)/liveserver:/src" -w /src $(GO_IMAGE) \
		sh -c 'go vet ./... && go test -race -count=1 ./...'

test-local: ## ローカルの Go で単体テスト
	cd liveserver && go vet ./... && go test -race -count=1 ./...

smoke:   ## 起動済み環境で API・JPEG・HLS・停止再開を確認
	./scripts/smoke-test.sh
