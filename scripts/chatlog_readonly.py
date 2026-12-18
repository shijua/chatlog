#!/usr/bin/env python3
"""Manage only the Mac's single-peer chatlog read-only gateway."""

import argparse
import fcntl
import http.client
import ipaddress
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import time


ROOT = Path(__file__).resolve().parents[1]
GATEWAY = ROOT / "bin/chatlog-readonly"
HOME = Path.home() / ".chatlog"
CONFIG = HOME / "readonly-gateway.json"
PID_FILE = HOME / "readonly-gateway.pid"
TAILNET = ipaddress.ip_network("100.64.0.0/10")


def command(config):
    host, _, port = config["addr"].rpartition(":")
    local = ipaddress.IPv4Address(host)
    peer = ipaddress.IPv4Address(config["allow_peer"])
    if port != "5030" or local not in TAILNET or peer not in TAILNET or local == peer:
        raise ValueError("invalid gateway configuration")
    return [str(GATEWAY), "--addr", f"{local}:5030", "--allow-peer", str(peer)]


def output(*args):
    result = subprocess.run(args, capture_output=True, text=True, timeout=5)
    if result.returncode not in (0, 1) or result.stderr.strip():
        raise RuntimeError(f"无法确认进程状态，请检查 {args[0]} 的权限")
    return result.stdout.strip()


def matches(pid, cmd):
    if pid <= 1:
        return False
    return (output("ps", "-ww", "-p", str(pid), "-o", "comm=") == cmd[0]
            and output("ps", "-ww", "-p", str(pid), "-o", "args=") == " ".join(cmd))


def listeners(addr):
    return {int(p) for p in output("lsof", "-nP", "-a", "-t", "-iTCP@" + addr,
                                   "-sTCP:LISTEN").split()}


def gateway_pid(cmd):
    try:
        pid = int(PID_FILE.read_text().strip())
    except FileNotFoundError:
        pid = 0
    owners = listeners(cmd[2])
    if matches(pid, cmd):
        if owners != {pid}:
            raise RuntimeError("网关 PID 与监听状态不一致，未操作")
        return pid
    if owners:
        raise RuntimeError("网关端口已被占用或 PID 不匹配，未操作")
    return None


def backend_ready():
    conn = http.client.HTTPConnection("127.0.0.1", 5030, timeout=5)
    try:
        conn.request("GET", "/api/v1/session?limit=1")
        return conn.getresponse().status == 200
    except (OSError, http.client.HTTPException):
        return False
    finally:
        conn.close()


def stop(pid, cmd):
    if not matches(pid, cmd):
        raise RuntimeError("进程已变化，未发送信号")
    os.kill(pid, signal.SIGTERM)
    for _ in range(50):
        if not matches(pid, cmd):
            PID_FILE.unlink(missing_ok=True)
            return
        time.sleep(0.1)
    raise RuntimeError("网关未及时退出，未强制终止")


def start(cmd):
    child = subprocess.Popen(cmd, cwd=ROOT, start_new_session=True,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                             stderr=subprocess.DEVNULL)
    try:
        for _ in range(50):
            if child.poll() is not None:
                break
            if listeners(cmd[2]) == {child.pid} and matches(child.pid, cmd):
                PID_FILE.write_text(f"{child.pid}\n")
                return child.pid
            time.sleep(0.1)
        raise RuntimeError("网关启动失败，请检查 Tailscale 地址和端口")
    except BaseException:
        if child.poll() is None:
            child.terminate()
        raise


def manage(action, cmd):
    pid = gateway_pid(cmd)
    if action == "stop":
        if pid:
            stop(pid, cmd)
        print("readonly 已停止")
        return 0
    ready = backend_ready()
    if action == "status":
        print(f"readonly: {pid or '未运行'}，本机后端: {'正常' if ready else '不可用'}")
        return 0 if pid and ready else 1
    if not ready:
        raise RuntimeError("本机后端不可用，未操作网关")
    if pid and action == "start":
        print(f"readonly 已在运行，PID {pid}")
        return 0
    if not GATEWAY.is_file() or not os.access(GATEWAY, os.X_OK):
        raise RuntimeError("未找到 bin/chatlog-readonly")
    if action == "restart" and pid:
        stop(pid, cmd)
        pid = None
    if not pid:
        pid = start(cmd)
    print(f"readonly 正在监听，PID {pid}")
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("start", "status", "restart", "stop"),
                        default="start", nargs="?")
    args = parser.parse_args()
    try:
        with CONFIG.open() as config:
            fcntl.flock(config, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return manage(args.action, command(json.load(config)))
    except BlockingIOError:
        print("另一个网关操作正在执行", file=sys.stderr)
    except (ValueError, KeyError, TypeError, AttributeError):
        print("请检查 ~/.chatlog/readonly-gateway.json 和网关 PID 文件", file=sys.stderr)
    except RuntimeError as err:
        print(err, file=sys.stderr)
    except (OSError, subprocess.SubprocessError) as err:
        print(f"网关操作失败 ({type(err).__name__})，请检查本地配置与权限", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
