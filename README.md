# cwMusic Connect

cwMusic Connect는 Navidrome 서버와 cwMusic Player 클라이언트 사이에서
기기 연동(여러 기기 사이의 재생 상태·대기열·환경설정 동기화)을 담당하는
자체 호스팅(self-hosted) 서버입니다. 음악 파일 자체는 Navidrome이 그대로
제공하고, Connect는 계정 확인과 기기 간 상태 동기화만 맡습니다.

- 기본 포트: `8080`
- 기본 데이터베이스: SQLite (MariaDB, PostgreSQL도 지원)
- 라이선스: GNU Affero General Public License v3.0 ([LICENSE](LICENSE) 참고)

## 설치

### 방법 1. Docker Compose (권장)

저장소에 포함된 `docker-compose.yml`을 그대로 쓰면 됩니다.

```bash
git clone https://github.com/ImWanderMaker/cwMusic-Connect.git
cd cwMusic-Connect
docker compose up -d
docker compose logs -f connect
```

- 컨테이너는 비루트 사용자(`10001:10001`)로 실행됩니다.
- 볼륨은 데이터(`connect-data` → `/data`), 설정(`connect-config` → `/config`),
  백업(`connect-backup` → `/backup`)으로 분리되어 있습니다.
- `docker-compose.yml`의 `environment` 주석을 풀어 Navidrome 주소 등을
  지정하거나, `config.example.env`를 복사한 `.env`를 `env_file`로 연결하세요.

이미지만 직접 실행하려면:

```bash
docker run -d --name cwmusic-connect \
  -p 8080:8080 \
  -v cwmusic-connect-data:/data \
  -e CONNECT_MUSIC_URL=https://music.example.com \
  -e CONNECT_PUBLIC_URL=https://connect.example.com \
  ghcr.io/imwandermaker/cwmusic-connect:latest
```

### 방법 2. 바이너리 직접 실행

릴리스에서 운영체제/아키텍처에 맞는 바이너리
(`cwmusic-connect-linux-amd64`, `cwmusic-connect-windows-amd64.exe`,
`cwmusic-connect-darwin-arm64` 등)를 받아 실행합니다.
Linux/macOS에서는 실행 권한을 먼저 주세요.

```bash
chmod +x cwmusic-connect-linux-amd64
CONNECT_DATA_DIR=./data \
CONNECT_MUSIC_URL=https://music.example.com \
CONNECT_PUBLIC_URL=https://connect.example.com \
./cwmusic-connect-linux-amd64
```

소스에서 직접 빌드하려면 Go 1.23 이상이 필요합니다.

```bash
go mod tidy
go build -o connect ./cmd/connect
./connect
```

실행 후 브라우저에서 `http://localhost:8080` (또는 설정한 공개 주소)에
접속하면 설치 마법사가 열립니다.

## 환경변수

| 변수 | 기본값 | 설명 |
| --- | --- | --- |
| `CONNECT_ADDR` | `:8080` | 수신 주소. 역방향 프록시 뒤에서는 `127.0.0.1:8080`처럼 로컬 전용으로 두는 것을 권장합니다. |
| `CONNECT_DATA_DIR` | `/data` (Docker) | 데이터 디렉터리. DB 파일과 런타임 데이터가 여기에 저장됩니다. |
| `CONNECT_BACKUP_DIR` | `CONNECT_DATA_DIR/backups` (Docker 이미지는 `/backup`) | 자동 백업 보관 디렉터리. |
| `CONNECT_TRUST_PROXY` | (꺼짐) | `1`이면 역방향 프록시의 `X-Forwarded-*` 헤더를 신뢰합니다. 프록시 뒤에서만 켜세요. 직접 공개된 서버에서 켜면 헤더 위조가 가능해집니다. |
| `CONNECT_DB_DRIVER` | `sqlite` | 데이터베이스 종류. `sqlite`, `mariadb`, `postgres` 중 하나. |
| `CONNECT_DB_DSN` | (비어 있음) | 데이터베이스 접속 문자열. 비우면 SQLite 기본 파일(`CONNECT_DATA_DIR` 아래)을 씁니다. 예시는 아래 참고. |
| `CONNECT_MUSIC_URL` | (비어 있음) | 클라이언트에 보여줄 Navidrome 공개 주소. 예: `https://music.example.com` |
| `CONNECT_MUSIC_INTERNAL_URL` | (비어 있음) | Connect가 계정 확인에 쓰는 Navidrome 내부 주소. 비우면 `CONNECT_MUSIC_URL`을 그대로 씁니다. 같은 Docker 네트워크 안이면 `http://navidrome:4533`처럼 내부 주소를 지정하세요. |
| `CONNECT_PUBLIC_URL` | (비어 있음) | 외부에서 접속하는 Connect 공개 주소. 예: `https://connect.example.com` |
| `CONNECT_TLS_CERT` | (비어 있음) | TLS 인증서 파일 경로. `CONNECT_TLS_KEY`와 함께 지정하면 Connect가 직접 HTTPS를 종료합니다. 역방향 프록시 뒤에서는 보통 비워둡니다. |
| `CONNECT_TLS_KEY` | (비어 있음) | TLS 개인키 파일 경로. |
| `CONNECT_ADMIN_USER` | (비어 있음) | 관리자 사전구성용 아이디. `CONNECT_ADMIN_PASSWORD`와 둘 다 지정하면 첫 실행 때 관리자 계정이 만들어집니다. |
| `CONNECT_ADMIN_PASSWORD` | (비어 있음) | 관리자 사전구성용 비밀번호. 설치가 끝나면 환경변수에서 지우세요. |

DSN 예시:

```text
# SQLite (파일 경로)
CONNECT_DB_DSN=/data/connect.db

# MariaDB
CONNECT_DB_DRIVER=mariadb
CONNECT_DB_DSN=connect:비밀번호@tcp(mariadb:3306)/connect?parseTime=true

# PostgreSQL
CONNECT_DB_DRIVER=postgres
CONNECT_DB_DSN=postgres://connect:비밀번호@postgres:5432/connect?sslmode=disable
```

외부 데이터베이스(MariaDB/PostgreSQL)를 쓸 때는 빈 데이터베이스와 전용
계정을 먼저 만들어 두세요. 스키마는 [`deploy/schema/`](deploy/schema/)의
`sqlite.sql`, `mariadb.sql`, `postgres.sql`에 정리되어 있습니다.

전체 예시는 [`config.example.env`](config.example.env)를 참고하세요.
비밀번호가 들어간 `.env` 파일은 `chmod 600 .env`로 권한을 제한하고,
저장소에 커밋하지 마세요.

## 설치 마법사와 설치번호

처음 실행하면 설치가 끝나지 않은 상태로 시작하고, 웹 화면에 설치
마법사가 열립니다. 아무나 설치를 가로채지 못하도록, 서버 로그(콘솔)에
일회용 **설치번호**가 출력됩니다.

1. 서버 로그에서 설치번호를 확인합니다.
   - Docker: `docker compose logs connect`
   - 바이너리: 실행한 터미널 출력
2. 브라우저에서 Connect 주소에 접속해 설치번호를 입력합니다.
3. Navidrome 주소(공개/내부), 공개 주소, 관리자 계정을 설정합니다.
4. 설치가 끝나면 설치번호는 무효가 되고, 이후에는 관리자 로그인으로만
   설정에 접근할 수 있습니다.

설치번호를 잃어버렸거나 만료됐으면 CLI로 새로 발급할 수 있습니다.
새 번호를 발급하면 이전 번호는 즉시 무효가 됩니다.

```bash
# Docker
docker compose exec connect /usr/local/bin/connect setup-code renew

# 바이너리
./connect setup-code renew
```

### 관리자 사전구성

`CONNECT_ADMIN_USER`와 `CONNECT_ADMIN_PASSWORD`를 둘 다 지정하고 처음
실행하면 관리자 계정이 자동으로 만들어지고, 설치 마법사의 관리자
설정 단계가 건너뛰어집니다. 자동화 배포에 편리하지만, 비밀번호가
환경변수에 남으므로 설치가 끝난 뒤에는 두 변수를 반드시 지우고
컨테이너/프로세스를 다시 시작하세요. 둘 중 하나만 지정하면 사전구성이
적용되지 않습니다.

## CLI 명령

서버 바이너리는 관리용 하위 명령을 제공합니다. 데이터 디렉터리는 서버와
같은 `CONNECT_DATA_DIR`(필요하면 `CONNECT_DB_DRIVER`/`CONNECT_DB_DSN`도)을
바라보게 한 상태에서 실행하세요. 비밀번호는 명령행 인자로 받지 않고
프롬프트로 입력받으므로 셸 기록에 남지 않습니다.

| 명령 | 설명 |
| --- | --- |
| `connect reset-password` | 관리자 비밀번호를 재설정합니다. 새 비밀번호를 프롬프트로 입력받습니다. |
| `connect reset-otp` | 관리자 OTP(2단계 인증)를 초기화합니다. OTP와 복구코드가 무효가 되며, 로그인 후 관리자 화면에서 다시 등록해야 합니다. |
| `connect setup-code renew` | 설치번호를 새로 발급합니다. 설치가 끝나기 전에만 쓸 수 있고, 이전 설치번호는 무효가 됩니다. |

Docker에서는 실행 중인 컨테이너 안에서 호출합니다.

```bash
docker compose exec connect /usr/local/bin/connect reset-password
docker compose exec connect /usr/local/bin/connect reset-otp
docker compose exec connect /usr/local/bin/connect setup-code renew
```

## 역방향 프록시

외부에 공개할 때는 HTTPS를 종료하는 역방향 프록시 뒤에 두는 것을
권장합니다. 이때 Connect는 `CONNECT_ADDR=127.0.0.1:8080`으로 로컬에서만
듣게 하고, `CONNECT_PUBLIC_URL`에는 외부 주소를, `CONNECT_TRUST_PROXY=1`을
지정해 프록시의 `X-Forwarded-*` 헤더를 신뢰하게 하세요.
기기 간 동기화에 WebSocket을 쓰므로 업그레이드 헤더 전달이 필요합니다.

### nginx

```nginx
server {
    listen 443 ssl;
    server_name connect.example.com;

    ssl_certificate     /etc/letsencrypt/live/connect.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/connect.example.com/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        # WebSocket 업그레이드
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout 3600s;
    }
}
```

### Caddy

```caddyfile
connect.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Caddy는 HTTPS 인증서 발급과 WebSocket 업그레이드를 자동으로 처리합니다.

프록시 없이 Connect가 직접 HTTPS를 종료하게 하려면
`CONNECT_TLS_CERT`와 `CONNECT_TLS_KEY`에 인증서/키 파일 경로를
지정하세요. Docker에서는 설정 볼륨(`/config`)에 파일을 넣고
`/config/tls.crt`, `/config/tls.key`처럼 지정하면 됩니다.

## 백업과 업데이트

### 백업

백업 대상은 데이터 볼륨(`/data`)입니다. 설정 파일(TLS 인증서 등)을
`/config`에 두었다면 함께 백업하세요.

- **SQLite**: 서버를 잠시 멈추거나, SQLite 온라인 백업으로 DB 파일을
  복사합니다. 단순 파일 복사는 쓰기 도중이면 깨질 수 있으니 서버를
  멈춘 상태에서 복사하는 것이 안전합니다.

  ```bash
  docker compose stop connect
  docker run --rm \
    -v cwmusic-connect_connect-data:/data:ro \
    -v "$PWD":/backup \
    alpine tar czf /backup/connect-data-$(date +%F).tar.gz -C /data .
  docker compose start connect
  ```

  (볼륨 이름은 `docker volume ls`로 확인하세요. Compose 프로젝트 이름에
  따라 접두사가 달라집니다.)

- **MariaDB**: `mysqldump` / `mariadb-dump`로 덤프를 뜹니다.
- **PostgreSQL**: `pg_dump`로 덤프를 뜹니다.

복원은 새 데이터 볼륨/데이터베이스에 백업을 풀어 넣고 같은 환경변수로
서버를 시작하면 됩니다.

### 업데이트

업데이트 전에 먼저 백업하세요. 스키마 마이그레이션은 서버 시작 시
자동으로 적용되며, 적용 이력은 `schema_history` 테이블에 남습니다.

```bash
# Docker Compose (이미지 사용 시)
docker compose pull
docker compose up -d

# 바이너리: 새 릴리스 바이너리로 교체한 뒤 재시작
```

문제가 생기면 이전 버전 이미지/바이너리로 되돌리고, 필요하면 업데이트
직전 백업으로 데이터를 복원하세요.

## 라이선스와 소스 코드 (AGPL)

cwMusic Connect는 **GNU Affero General Public License v3.0
(AGPL-3.0-only)** 으로 배포됩니다. 전문은 [LICENSE](LICENSE)에 있습니다.

AGPL은 네트워크로 서비스를 제공하는 경우에도 소스 코드를 제공할 것을
요구합니다. 이 서버를 수정해서 다른 사람이 접속할 수 있게 운영한다면,
수정한 소스 코드를 그 사용자들이 받을 수 있게 공개해야 합니다.

- 원본 소스 코드: https://github.com/ImWanderMaker/cwMusic-Connect
- Docker 이미지는 GHCR(`ghcr.io/imwandermaker/cwmusic-connect`)로
  배포되며, 각 태그 이미지는 같은 이름의 Git 태그 소스에서 빌드됩니다.
