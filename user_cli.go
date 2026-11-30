package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

const userCLIHelp = `dun user status [USER]
dun user add [NAME] [--protocols reality,ws,anytls,hy2] [--expires VALUE]
dun user disable|enable|delete|links USER
dun user set-expire USER permanent|30|+30|-10|YYYY-MM-DD|RFC3339
dun user set-protocols USER all|none|reality,ws,anytls,hy2
dun user check-downgrade
dun api status|enable|rotate|disable|help`

func userCommand(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(userCLIHelp)
		return nil
	}
	if len(args) == 1 && args[0] == "check-downgrade" {
		if err := verifyUserDowngrade(); err != nil {
			return err
		}
		fmt.Println("用户配置允许降级，请按指南备份并替换二进制")
		return nil
	}
	req, err := parseUserCLI(args)
	if err != nil {
		return err
	}
	resp, err := runUserRequest(req)
	if err != nil {
		return err
	}
	return printUserResponse(resp)
}

func parseUserCLI(args []string) (UserRequest, error) {
	req := UserRequest{Action: strings.ReplaceAll(args[0], "-", "_")}
	invalid := func() (UserRequest, error) {
		return UserRequest{}, fmt.Errorf("%w，请运行 dun user help", errUserInvalid)
	}
	values := args[1:]
	switch req.Action {
	case "status":
		if len(values) > 1 {
			return invalid()
		}
	case "add":
		for len(values) > 0 {
			arg := values[0]
			values = values[1:]
			switch arg {
			case "--protocols", "--expires":
				if len(values) == 0 || strings.HasPrefix(values[0], "--") {
					return invalid()
				}
				if arg == "--protocols" {
					if req.Protocols != nil {
						return invalid()
					}
					req.Protocols = splitUserProtocols(values[0])
				} else {
					if req.Expires != "" {
						return invalid()
					}
					req.Expires = values[0]
				}
				values = values[1:]
			default:
				if req.Name != "" || strings.HasPrefix(arg, "-") {
					return invalid()
				}
				req.Name = arg
			}
		}
	case "disable", "enable", "delete", "links":
		if len(values) != 1 {
			return invalid()
		}
	case "set_expire", "set_protocols":
		if len(values) != 2 {
			return invalid()
		}
		if req.Action == "set_expire" {
			req.Expires = values[1]
		} else {
			req.Protocols = splitUserProtocols(values[1])
		}
	default:
		return invalid()
	}
	if req.Action != "add" && len(values) > 0 {
		req.User = values[0]
	}
	return req, nil
}

func splitUserProtocols(raw string) []string {
	if strings.EqualFold(raw, "none") {
		return []string{}
	}
	return strings.Split(raw, ",")
}

func printUserResponse(resp UserResponse) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(resp)
}

func userMenu() {
	for {
		hr()
		info("用户管理")
		i := choose([]string{"用户列表", "用户详情", "新增用户", "禁用用户", "恢复用户", "删除用户", "设置或调整有效期", "设置可用协议", "获取节点链接及订阅", "远程 API 管理", "返回主菜单"}, 11)
		req := UserRequest{}
		switch i {
		case -1, 10:
			return
		case 9:
			userAPIMenu()
			continue
		case 0:
			req.Action = "status"
		case 2:
			req.Action = "add"
			req.Name = ask("用户名（回车自动生成，0 返回）", "自动")
			if req.Name == "0" {
				continue
			}
			if req.Name == "自动" {
				req.Name = ""
			}
			protocols := ask("可用协议 reality,ws,anytls,hy2（逗号分隔）", "all")
			req.Protocols = splitUserProtocols(protocols)
			req.Expires = ask("有效期（天数、UTC 到期时间或 permanent）", "permanent")
		default:
			actions := map[int]string{1: "status", 3: "disable", 4: "enable", 5: "delete", 6: "set_expire", 7: "set_protocols", 8: "links"}
			req.Action = actions[i]
			req.User = ask("用户名或 ID（0 返回）", "0")
			if req.User == "0" {
				continue
			}
			if req.Action == "delete" && !confirm("确定删除该用户并撤销其代理认证？", false) {
				continue
			}
			if req.Action == "set_expire" {
				req.Expires = ask("有效期（30、+30、-10、UTC 到期时间或 permanent）", "返回")
				if req.Expires == "返回" {
					continue
				}
			}
			if req.Action == "set_protocols" {
				raw := ask("可用协议（all、none 或逗号分隔，0 返回）", "0")
				if raw == "0" {
					continue
				}
				req.Protocols = splitUserProtocols(raw)
			}
		}
		resp, err := runUserRequest(req)
		if err == nil {
			err = printUserResponse(resp)
		}
		if err != nil {
			warn("%v", err)
		}
	}
}

func userAPIMenu() {
	for {
		hr()
		i := choose([]string{"查看状态", "启用远程 HTTPS API", "轮换管理 Token", "停用 API", "帮助", "返回用户管理"}, 6)
		if i < 0 || i == 5 {
			return
		}
		if i >= 1 && i <= 3 && !confirm("确定更改管理 API 设置？", false) {
			continue
		}
		if err := userAPICommand([]string{[]string{"status", "enable", "rotate", "disable", "help"}[i]}); err != nil {
			warn("%v", err)
		}
	}
}
