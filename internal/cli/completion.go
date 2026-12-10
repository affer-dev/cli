package cli

import "fmt"

// cmdCompletion emits shell completion scripts.
func (c *CLI) cmdCompletion(args []string) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(c.out(), "usage: afference completion <bash|zsh|fish>")
		return ExitOK
	}
	if len(args) != 1 {
		fmt.Fprintln(c.err(), "usage: afference completion <bash|zsh|fish>")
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
		fmt.Fprintf(c.err(), "afference completion: unknown shell %q (want bash|zsh|fish)\n", args[0])
		return ExitUsage
	}
	return ExitOK
}

const afferenceCommands = "run tui resume fork archive unarchive delete queue migrate-rollouts sessions models mcp auth config trust untrust telemetry doctor serve upgrade completion version help"

const bashCompletion = `# afference bash completion
_afference_completions() {
  local cur="${COMP_WORDS[COMP_CWORD]}"
  local prev="${COMP_WORDS[COMP_CWORD-1]}"
  if [[ $COMP_CWORD -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "` + afferenceCommands + `" -- "$cur") )
    return 0
  fi
  case "$prev" in
    --config|--data-dir|--sandbox|--map-budget|--model|--provider|--limit|--session-id|--output-format|--input-format|--max-turns|--permission-mode|--transport|--url|--env|--header|--thread|--before-turn|--name|--dir|--port|--verify|--loop-max|--allowed-tools|--disallowed-tools|--add-dir)
      COMPREPLY=() ;;
    completion)
      COMPREPLY=( $(compgen -W "bash zsh fish" -- "$cur") ) ;;
    sessions)
      COMPREPLY=( $(compgen -W "list show fork archive unarchive pin unpin delete rename revert turns items queue backfill migrate --all --archived --pinned --limit --json --force --apply" -- "$cur") ) ;;
    models)
      COMPREPLY=( $(compgen -W "--provider --all --json --refresh --offline" -- "$cur") ) ;;
    mcp)
      COMPREPLY=( $(compgen -W "list add remove get serve-proxy --transport --url --env --header" -- "$cur") ) ;;
    config)
      COMPREPLY=( $(compgen -W "get set list show schema --global" -- "$cur") ) ;;
    trust|untrust)
      COMPREPLY=( $(compgen -W "--dir" -- "$cur") ) ;;
    telemetry)
      COMPREPLY=( $(compgen -W "status enable disable stats inspect clear flush --mode --endpoint --days --model --provider --limit --global --json" -- "$cur") ) ;;
    doctor)
      COMPREPLY=( $(compgen -W "--json --offline" -- "$cur") ) ;;
    serve)
      COMPREPLY=( $(compgen -W "--port --sandbox --map-budget --offline" -- "$cur") ) ;;
    upgrade)
      COMPREPLY=( $(compgen -W "--check --offline" -- "$cur") ) ;;
    auth)
      COMPREPLY=( $(compgen -W "login logout status list" -- "$cur") ) ;;
    run)
      COMPREPLY=( $(compgen -W "--resume --fork --continue --last --ephemeral --name --session-id --print --quiet --usage --output-format --input-format --max-turns --model --permission-mode --sandbox --map-budget --offline --image --verify --loop --loop-max --allowed-tools --disallowed-tools --add-dir --dangerously-skip-permissions --config" -- "$cur") ) ;;
    resume)
      COMPREPLY=( $(compgen -W "--last --all --archived --print --model --json" -- "$cur") ) ;;
    fork)
      COMPREPLY=( $(compgen -W "--last --before-turn --name --print --open --json" -- "$cur") ) ;;
    queue)
      COMPREPLY=( $(compgen -W "--thread --message --mode --resume --list --clear --json" -- "$cur") ) ;;
    migrate-rollouts)
      COMPREPLY=( $(compgen -W "--apply --thread --session --json" -- "$cur") ) ;;
    *)
      COMPREPLY=( $(compgen -W "--config --data-dir --offline --version --help" -- "$cur") ) ;;
  esac
}
complete -o default -F _afference_completions affer
`

const zshCompletion = `#compdef afference
# afference zsh completion
_afference() {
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
        models) _values flags --provider --all --json --refresh --offline ;;
        auth) _values action login logout status list ;;
        config) _values action get set list show schema ;;
        trust|untrust) _values flags --dir ;;
        telemetry) _values action status enable disable stats inspect clear flush ;;
        doctor) _values flags --json --offline ;;
        serve) _values flags --port --sandbox --map-budget --offline ;;
        upgrade) _values flags --check --offline ;;
        mcp) _values action list add remove get serve-proxy --transport --url --env --header ;;
        run) _values flags --resume --fork --continue --last --ephemeral --name --session-id --print --quiet --usage --output-format --input-format --max-turns --model --permission-mode --sandbox --map-budget --offline --image --verify --loop --loop-max --allowed-tools --disallowed-tools --add-dir --dangerously-skip-permissions --config ;;
      esac ;;
  esac
}
compdef _afference affer
`

const fishCompletion = `# afference fish completion
complete -c afference -n "__fish_use_subcommand" -a "` + afferenceCommands + `"
complete -c afference -l config -d 'extra config path' -r
complete -c afference -l data-dir -d 'override data directory' -r
complete -c afference -l sandbox -d 'OS command sandbox mode' -r
complete -c afference -l map-budget -d 'repo-map prompt token budget' -r
complete -c afference -l offline -d 'strict offline mode (local runtimes only)'
complete -c afference -l version -d 'print version'
complete -c afference -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
complete -c afference -n "__fish_seen_subcommand_from sessions" -a "list show fork archive unarchive pin unpin delete rename revert turns items queue backfill migrate"
complete -c afference -n "__fish_seen_subcommand_from models" -l provider -r
complete -c afference -n "__fish_seen_subcommand_from models" -l all
complete -c afference -n "__fish_seen_subcommand_from models" -l json
complete -c afference -n "__fish_seen_subcommand_from models" -l refresh
complete -c afference -n "__fish_seen_subcommand_from models" -l offline
complete -c afference -n "__fish_seen_subcommand_from auth" -a "login logout status list"
complete -c afference -n "__fish_seen_subcommand_from config" -a "get set list show schema"
complete -c afference -n "__fish_seen_subcommand_from trust untrust" -l dir -r
complete -c afference -n "__fish_seen_subcommand_from telemetry" -a "status enable disable stats inspect clear flush"
complete -c afference -n "__fish_seen_subcommand_from doctor" -l json
complete -c afference -n "__fish_seen_subcommand_from doctor" -l offline
complete -c afference -n "__fish_seen_subcommand_from serve" -l port -r
complete -c afference -n "__fish_seen_subcommand_from serve" -l sandbox -r
complete -c afference -n "__fish_seen_subcommand_from serve" -l map-budget -r
complete -c afference -n "__fish_seen_subcommand_from serve" -l offline
complete -c afference -n "__fish_seen_subcommand_from upgrade" -l check
complete -c afference -n "__fish_seen_subcommand_from upgrade" -l offline
complete -c afference -n "__fish_seen_subcommand_from mcp" -a "list add remove get serve-proxy"
complete -c afference -n "__fish_seen_subcommand_from mcp" -l header -r
complete -c afference -n "__fish_seen_subcommand_from run" -l verify -r
complete -c afference -n "__fish_seen_subcommand_from run" -l loop
complete -c afference -n "__fish_seen_subcommand_from run" -l loop-max -r
complete -c afference -n "__fish_seen_subcommand_from run" -l allowed-tools -r
complete -c afference -n "__fish_seen_subcommand_from run" -l disallowed-tools -r
complete -c afference -n "__fish_seen_subcommand_from run" -l add-dir -r
`
