# ~/.bashrc for an interactive login shell - ssh, a console - which reads ~/.bash_profile,
# ~/.bash_login or ~/.profile instead: a PATH a person put in ~/.bashrc was missing over ssh.
# Debian's and Fedora's skeleton files source it from there; a home construct install makes has
# none, and a skeleton would reach only homes made after it. Once the person writes one of the
# three, sourcing ~/.bashrc from it is theirs, as on those distributions.
if [ -n "$BASH_VERSION" ] && [ -r "$HOME/.bashrc" ] &&
	[ ! -e "$HOME/.bash_profile" ] && [ ! -e "$HOME/.bash_login" ] && [ ! -e "$HOME/.profile" ]; then
	case $- in
	*i*) . "$HOME/.bashrc" ;;
	esac
fi
