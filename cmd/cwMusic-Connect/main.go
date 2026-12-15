// SPDX-License-Identifier: AGPL-3.0-only
package main

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ImWanderMaker/cwMusic-Connect/internal/connect"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Println("cwMusic Connect", connect.Version)
			return
		case "reset-password":
			if err := connect.ResetAdminPassword(connect.ConfigFromEnv(), readPasswordArg(args)); err != nil {
				log.Fatal(err)
			}
			fmt.Println("관리자 비밀번호를 재설정했어요")
			return
		case "reset-otp":
			if err := connect.ResetAdminOTP(connect.ConfigFromEnv()); err != nil {
				log.Fatal(err)
			}
			fmt.Println("관리자 OTP를 초기화했어요")
			return
		case "setup-code":
			if len(args) > 1 && args[1] == "renew" {
				if err := renewSetupCode(); err != nil {
					log.Fatal(err)
				}
				return
			}
			log.Fatal("사용법: cwMusic-Connect setup-code renew")
		case "serve":
			// 그대로 아래로 진행
		default:
			log.Fatalf("알 수 없는 명령: %s (serve|version|reset-password|reset-otp|setup-code renew)", args[0])
		}
	}
	srv, err := connect.NewServer(connect.ConfigFromEnv())
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(srv.ListenAndServe())
}

func readPasswordArg(args []string) string {
	if len(args) > 1 {
		return args[1]
	}
	fmt.Print("새 관리자 비밀번호(15자 이상): ")
	sc := bufio.NewScanner(os.Stdin)
	if sc.Scan() {
		return strings.TrimSpace(sc.Text())
	}
	return ""
}

func renewSetupCode() error {
	cfg := connect.ConfigFromEnv()
	// 설치 완료 후에는 거부한다(명세 8.6). setup-code.txt는
	// 설치 시 삭제되며, 서버는 설치 전에만 코드를 받는다.
	srv, err := connect.NewServer(cfg)
	if err != nil {
		return err
	}
	if srv.SetupDone() {
		return fmt.Errorf("설치가 이미 완료돼 설치 인증번호를 재발급할 수 없어요")
	}
	code := srv.RenewSetupCode()
	fmt.Println("설치 인증번호:", code, "(30분 유효)")
	_ = filepath.Join(cfg.DataDir, "setup-code.txt")
	_ = strconv.Itoa
	_ = time.Now
	return nil
}
