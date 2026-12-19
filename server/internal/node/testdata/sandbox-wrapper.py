#!/usr/bin/python3 -I
"""Example sandbox wrapper."""
import os
import pathlib
import pwd
import stat
import sys

if len(sys.argv) < 3 or sys.argv[1] not in ('claude','codex','agy'):
    sys.exit('usage')
tag, cmd = sys.argv[1], sys.argv[2:]
h = pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()
cfg_dir = h / 'workspace/example-stack'
cfg_file = cfg_dir / '.filtered-env'
for key in ('STRIP_ENV_1', 'STRIP_ENV_2', 'STRIP_ENV_3',
            'STRIP_ENV_4'):
    os.environ.pop(key, None)
os.environ.update(APP_CFG_FILE_A=str(cfg_file), APP_CFG_FILE_B=str(cfg_file))

bwrap = str(h/'.local/bin/bwrap')
args = [bwrap, '--unshare-user', '--unshare-pid', '--die-with-parent','--cap-drop','ALL',
        '--bind','/','/', '--dev-bind','/dev','/dev', '--proc','/proc',
        '--setenv','SANDBOX_ACTIVE','1']

def deny(p):
    fd = os.open('/dev/null',os.O_RDONLY)
    os.set_inheritable(fd,True)
    args.extend(['--perms','000','--ro-bind-data',str(fd),p])

def tmpfs_0700(p):
    sp = str(p)
    args.extend(['--tmpfs', sp, '--chmod', '0700', sp])

daemon_dir = pathlib.Path('/tmp/codex-daemon-' + str(os.getuid()))
state_dirs = []
if tag == 'codex':
    for sub in ('app-server-control', 'app-server-daemon'):
        d = h / '.codex' / sub
        if d.is_dir():
            state_dirs.append(d.resolve())

runtime = pathlib.Path('/run/user') / str(os.getuid())
sockets = (runtime/'bus', runtime/'systemd/private')
nested = os.path.ismount(cfg_dir) and cfg_file.is_file() and not os.access(cfg_dir/'.env', os.R_OK)
if nested:
    sockets_masked = all(p.is_file() and not os.access(p, os.R_OK) for p in sockets)
    if not sockets_masked:
        for p in sockets:
            if not p.is_socket():
                sys.exit('err')
            deny(p)
    daemon_ok = (
        not daemon_dir.is_symlink()
        and daemon_dir.is_dir()
        and os.path.ismount(daemon_dir)
        and stat.S_IMODE(daemon_dir.lstat().st_mode) == 0o700
    )
    missing_state = [d for d in state_dirs if not os.path.ismount(d)]
    if sockets_masked and daemon_ok and not missing_state:
        os.execv(cmd[0], cmd)
    if not daemon_ok:
        tmpfs_0700(daemon_dir)
    for d in missing_state:
        tmpfs_0700(d)
    os.execv(bwrap, args+['--']+cmd)

for p in sockets:
    if not p.is_socket():
        sys.exit('err')
    deny(p)

allow = {b'EXAMPLE_KEY_A', b'EXAMPLE_KEY_B', b'EXAMPLE_KEY_C'}
config = {}
with (cfg_dir/'.env').open('rb') as src:
    for line in src:
        k, sep, v = line.rstrip(b'\r\n').partition(b'=')
        if k in allow:
            if not sep or not v or k in config:
                sys.exit('err')
            config[k] = v
if config.keys() != allow:
    sys.exit('err')
data = b''.join(k+b'='+v+b'\n' for k,v in config.items())
r,w = os.pipe()
if len(data) > 4096 or os.write(w,data) != len(data):
    sys.exit('err')
os.close(w)
os.set_inheritable(r,True)
args += ['--tmpfs',cfg_dir,'--ro-bind',cfg_dir/'bin',cfg_dir/'bin',
         '--perms','0400','--file',str(r),cfg_file]

deny(cfg_dir/'.env')
args += ['--remount-ro',cfg_dir]
for p in (pathlib.Path('/tmp/example-snap-a/host.environ'),
          pathlib.Path('/tmp/example-snap-b/host.environ'),
          h/'.cache/example-tool/shell_snapshots/snap-a.sh',
          h/'.app-home/secret.key', h/'.app-home/extensions/example.sock',
          *(h/'.app-home').glob('state.json*')):
    if p.exists():
        deny(p)
for p in (h/'.app-home/managers',h/'.config/example-masked-a',
          h/'.config/example-masked-b', h/'.config/example-masked-c'):
    if p.is_dir():
        args += ['--tmpfs',p,'--chmod','000',p,'--remount-ro',p]
tmpfs_0700(daemon_dir)
for d in state_dirs:
    tmpfs_0700(d)
if tag == 'claude':
    sessions = pathlib.Path(os.environ.get('CLAUDE_CONFIG_DIR') or h/'.claude')/'sessions'
    if sessions.is_dir():
        args += ['--tmpfs',sessions.resolve()]
os.execv(bwrap, args+['--']+cmd)
