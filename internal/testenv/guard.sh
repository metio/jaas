# SPDX-FileCopyrightText: The jaas Authors
# SPDX-License-Identifier: 0BSD

# Ends the etcd and kube-apiserver of one envtest control plane once the test
# process that started them is gone.
#
# stdin is a pipe whose only write end the test process holds, so end of file
# means that process has ended, whatever ended it. A line on stdin asks for a
# sweep, which is answered with "swept" once no process is left. GUARD_DIR is
# the private directory of the control plane: its processes are recognised by
# the arguments that name it, and it is removed last.

trap '' HUP INT TERM
# An empty value would match every process with an absolute data directory.
: "${GUARD_DIR:?}"
user=$(id -u) || exit 1

sweep() {
  attempts=0
  while :; do
    processes=$(ps -ww -U "$user" -o pid= -o args=) || exit 1
    # bash 3.2, the sh of macOS, needs the opening parenthesis of the pattern.
    pids=$(printf '%s\n' "$processes" | while read -r pid command; do
      case "$command" in
        (*"--data-dir=$GUARD_DIR/"* | *"--cert-dir=$GUARD_DIR/"*) echo "$pid" ;;
      esac
    done)
    [ -n "$pids" ] || return 0
    # KILL, because a kube-apiserver can ignore TERM once its etcd is gone.
    # shellcheck disable=SC2086 # one argument per pid
    kill -KILL $pids 2>/dev/null
    attempts=$((attempts + 1))
    [ "$attempts" -lt 100 ] || exit 1
    sleep 0.1
  done
}

while read -r _; do
  sweep
  echo swept
done
sweep
rm -rf -- "$GUARD_DIR"
