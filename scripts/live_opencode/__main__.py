from pathlib import Path
import argparse
import sys
from .contract import LiveError
from .plan import create_plan,write_plan,load_plan,verify_identity

def main(argv=None):
    p=argparse.ArgumentParser(description='Manually confirmed OpenCode → Router tests')
    sub=p.add_subparsers(dest='command',required=True)
    prepare=sub.add_parser('plan');prepare.add_argument('--provider',required=True);prepare.add_argument('--case',required=True);prepare.add_argument('--target-provider')
    repo=Path(__file__).resolve().parents[2]
    prepare.add_argument('--package',type=Path,default=repo.parent/'dist/current');prepare.add_argument('--opencode',type=Path,default=Path('/opt/homebrew/bin/opencode'));prepare.add_argument('--env-file',type=Path,default=repo.parent/'.env')
    run=sub.add_parser('run');run.add_argument('--plan',type=Path,required=True)
    replay_parser=sub.add_parser('replay');replay_parser.add_argument('--evidence',type=Path,required=True)
    clean=sub.add_parser('cleanup');clean.add_argument('--apply',action='store_true',help='Delete eligible diagnostic files; default is preview')
    args=p.parse_args(argv)
    try:
        if args.command in ('replay','cleanup'):
            from .contract import canonical
            if args.command=='replay':
                from .diagnostics import replay
                result=replay(args.evidence)
            else:
                from .retention import cleanup_diagnostics
                result=cleanup_diagnostics(repo/'.router-live-tests',apply=args.apply)
            print(canonical(result).decode());return 0
        if args.command=='plan':
            plan=create_plan(repo,args.provider,args.case,args.package,args.opencode,args.env_file,target_provider_id=args.target_provider)
            print(write_plan(plan));return 0
        from .approval import confirm_once
        from .prerequisites import verify_prerequisite_refs,register_started,register_finished
        from .runner import run_authorized
        from .report import evaluate,write_report
        plan=load_plan(args.plan);verify_identity(plan)
        verify_prerequisite_refs(plan,Path(plan.repo)/'.router-live-tests')
        authorization=confirm_once(plan)
        try:
            register_started(plan,Path(plan.repo)/'.router-live-tests')
        except LiveError:
            from .contract import Evidence,CleanupResult
            evidence=Evidence([],[],[],{},[],[],'prerequisite_failed',0,CleanupResult())
        else: evidence=run_authorized(plan,authorization)
        report=evaluate(plan,evidence);path=write_report(plan,report)
        register_finished(plan,path,Path(plan.repo)/'.router-live-tests')
        print(report['status']+' '+str(path))
        return 0 if report['status']=='PASS' else 3 if report['status']=='NOT_RUN' else 4
    except LiveError as e:
        print(str(e),file=sys.stderr);return 3 if str(e).startswith('prerequisite_failed') else 2
    except (OSError,ValueError,KeyError,TypeError):
        print('input_unavailable',file=sys.stderr);return 2
if __name__=='__main__': sys.exit(main())
