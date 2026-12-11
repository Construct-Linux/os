# Ghostty's shell integration for the Wolfi container's bash, which distrobox enter starts as a
# login shell: without it Ghostty never learns the shell is at its prompt, and asks before closing
# the window. Linked into the container's /etc/profile.d (etc/distrobox/distrobox.conf).
# distrobox passes Ghostty's environment in, GHOSTTY_RESOURCES_DIR the host's path, which the
# container sees under /run/host; unset outside Ghostty, so another terminal gets none of it.
if [ -n "${BASH_VERSION-}" ] && [ -n "${GHOSTTY_RESOURCES_DIR-}" ] &&
	[ -r /run/host/usr/share/ghostty/shell-integration/bash/ghostty.bash ]; then
	GHOSTTY_RESOURCES_DIR=/run/host/usr/share/ghostty
	builtin source "$GHOSTTY_RESOURCES_DIR/shell-integration/bash/ghostty.bash"
fi
