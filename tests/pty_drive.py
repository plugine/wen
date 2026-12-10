#!/usr/bin/env python3
"""真实场景 PTY 驱动：在伪终端里运行 wen，按脚本发送审批按键，捕获全部输出。
用法: pty_drive.py <cwd> <keys-script> -- <argv...>
keys-script: 逗号分隔的动作，如 "wait:?,key:\\n" 表示等到出现 '?' 审批行后按 Enter。
简化协议: 每个动作是 '<pattern>=<keys>'，按序等待 pattern 出现后发送 keys（\\n \\x1b 等转义）。
无 pattern 的动作 '=keys' 表示立即发送。最后等待进程结束，输出全部 transcript 与退出码。
"""
import os, pty, select, subprocess, sys, time, errno

def main():
    cwd = sys.argv[1]
    script = sys.argv[2]
    assert sys.argv[3] == '--'
    argv = sys.argv[4:]
    actions = []
    if script:
        for part in script.split(';'):
            if not part:
                continue
            pat, _, keys = part.partition('=')
            # 只替换 ASCII 转义，保留 UTF-8 中文（unicode_escape 会破坏多字节）
            keys = keys.replace('\\n', '\n').replace('\\r', '\r').replace('\\t', '\t')
            keys = keys.replace('\\x03', '\x03').replace('\\x1b', '\x1b')
            actions.append((pat, keys))

    pid, fd = pty.fork()
    if pid == 0:
        os.chdir(cwd)
        os.environ['TERM'] = 'xterm-256color'
        os.environ['WEN_SHELL'] = 'zsh'
        os.execvp(argv[0], argv)
        os._exit(127)

    buf = b''
    transcript = b''
    ai = 0
    deadline = time.time() + 120
    status = None
    while time.time() < deadline:
        if status is None:
            try:
                wpid, st = os.waitpid(pid, os.WNOHANG)
                if wpid == pid:
                    status = st
            except ChildProcessError:
                status = 0
        r, _, _ = select.select([fd], [], [], 0.1)
        if r:
            try:
                data = os.read(fd, 65536)
            except OSError:
                data = b''
            if not data:
                if status is not None:
                    break
                continue
            buf += data
            transcript += data
        # fire actions whose pattern appeared
        while ai < len(actions):
            pat, keys = actions[ai]
            if pat == '' or pat.encode() in buf:
                if keys:
                    os.write(fd, keys.encode())
                buf = b''  # reset match window
                ai += 1
                time.sleep(0.15)
            else:
                break
        if status is not None and ai >= len(actions):
            # drain remaining output
            time.sleep(0.3)
            while True:
                r, _, _ = select.select([fd], [], [], 0.2)
                if not r:
                    break
                try:
                    data = os.read(fd, 65536)
                except OSError:
                    break
                if not data:
                    break
                transcript += data
            break
    if status is None:
        os.kill(pid, 9)
        _, status = os.waitpid(pid, 0)
    code = os.waitstatus_to_exitcode(status) if hasattr(os, 'waitstatus_to_exitcode') else (status >> 8)
    sys.stdout.buffer.write(transcript)
    sys.stdout.flush()
    print(f"\n[EXIT={code}]", flush=True)
    sys.exit(0 if code == 0 else 1)

if __name__ == '__main__':
    main()