package cli

import (
	"fmt"
	"os"
)

// cmdCompletion emits shell completion scripts.
func (c *CLI) cmdCompletion(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(c.err(), "usage: affer completion <bash|zsh|fish>")
		return ExitUsage
	}
	switch args[0] {
	case "bash":
		fmt.Fprint(c.out(), bashCompletion)
	case "zsh":
		fmt.Fprint(c.out(), zshCompletion)
	case "fish":
		fmt.Fprint(c.out(), fishCompletion)
	default:
		fmt.Fprintf(c.err(), "affer completion: unknown shell %q (want bash|zsh|fish)\n", args[0])
		return ExitUsage
	}
	return ExitOK
}

const afferCommands = "run tui resume fork archive unarchive delete queue migrate-rollouts sessions models mcp auth config trust untrust telemetry doctor serve upgrade completion version help"

const bashCompletion = `# affer bash completion
_affer_completions() {
  local cur="${COMP_WORDS[COMP_CWORD]}"
  local prev="${COMP_WORDS[COMP_CWORD-1]}"
  if [[ $COMP_CWORD -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "` + afferCommands + `" -- "$cur") )
    return 0
  fi
  case "$prev" in
    --config|--data-dir|--sandbox|--map-budget|--model|--provider|--limit|--session-id|--output-format|--input-format|--max-turns|--permission-mode|--transport|--url|--env|--thread|--before-turn|--name)
      COMPREPLY=() ;;
    completion)
      COMPREPLY=( $(compgen -W "bash zsh fish" -- "$cur") ) ;;
    sessions)
      COMPREPLY=( $(compgen -W "list show fork archive unarchive pin unpin delete rename revert turns items queue backfill migrate --all --archived --pinned --limit --json --force --apply" -- "$cur") ) ;;
    mcp)
      COMPREPLY=( $(compgen -W "list add remove serve-proxy --transport --url --env" -- "$cur") ) ;;
    config)
      COMPREPLY=( $(compgen -W "get set list --global" -- "$cur") ) ;;
    telemetry)
      COMPREPLY=( $(compgen -W "status enable disable stats inspect clear flush --mode --endpoint --days --model --provider --limit --global --json" -- "$cur") ) ;;
    auth)
      COMPREPLY=( $(compgen -W "login logout status list" -- "$cur") ) ;;
    run)
      COMPREPLY=( $(compgen -W "--resume --fork --continue --last --ephemeral --name --session-id --print --quiet --usage --output-format --input-format --max-turns --model --permission-mode --sandbox --map-budget --offline --image --dangerously-skip-permissions --config" -- "$cur") ) ;;
    resume)
      COMPREPLY=( $(compgen -W "--last --all --archived --print --model --json" -- "$cur") ) ;;
    fork)
      COMPREPLY=( $(compgen -W "--last --before-turn --name --print --open --json" -- "$cur") ) ;;
    queue)
      COMPREPLY=( $(compgen -W "--thread --message --mode --resume --list --clear --json" -- "$cur") ) ;;
    migrate-rollouts)
      COMPREPLY=( $(compgen -W "--apply --thread --session --json" -- "$cur") ) ;;
    *)
      COMPREPLY=( $(compgen -W "--config --data-dir --version --help" -- "$cur") ) ;;
  esac
}
complete -o default -F _affer_completions affer
`

const zshCompletion = `#compdef affer
# affer zsh completion
_affer() {
  local -a commands
  commands=(run tui resume fork archive unarchive delete queue migrate-rollouts sessions models mcp auth config trust untrust telemetry doctor serve upgrade completion version help)
  _arguments -C \
    '--config[extra config path]' \
    '--data-dir[override data directory]' \
    '--sandbox[OS command sandbox mode]' \
    '--map-budget[repo-map prompt token budget]' \
    '--offline[strict offline mode (local runtimes only)]' \
    '--no-telemetry[disable telemetry for this run]' \
    '--version[print version]' \
    '--help[print help]' \
    '1:command:->cmds' \
    '*::args:->args'
  case $state in
    cmds) _describe 'command' commands ;;
    args)
      case $words[1] in
        completion) _values shell bash zsh fish ;;
        sessions) _values action list show fork archive unarchive pin unpin delete rename revert turns items queue backfill migrate ;;
        auth) _values action login logout status list ;;
        config) _values action get set list ;;
        telemetry) _values action status enable disable stats inspect clear flush ;;
        mcp) _values action list add remove serve-proxy ;;
      esac ;;
  esac
}
compdef _affer affer
`

const fishCompletion = `# affer fish completion
complete -c affer -n "__fish_use_subcommand" -a "` + afferCommands + `"
complete -c affer -l config -d 'extra config path' -r
complete -c affer -l data-dir -d 'override data directory' -r
complete -c affer -l sandbox -d 'OS command sandbox mode' -r
complete -c affer -l map-budget -d 'repo-map prompt token budget' -r
complete -c affer -l version -d 'print version'
complete -c affer -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
complete -c affer -n "__fish_seen_subcommand_from sessions" -a "list show fork archive unarchive pin unpin delete rename revert turns items queue backfill migrate"
complete -c affer -n "__fish_seen_subcommand_from auth" -a "login logout status list"
complete -c affer -n "__fish_seen_subcommand_from config" -a "get set list"
complete -c affer -n "__fish_seen_subcommand_from telemetry" -a "status enable disable stats inspect clear flush"
complete -c affer -n "__fish_seen_subcommand_from mcp" -a "list add remove serve-proxy"
`

var _ = os.Stdout
