"""Shared immutable release identity; validation happens before side effects."""
from dataclasses import dataclass
import re


class ReleaseError(Exception):
    def __init__(self, code: str):
        self.code = code
        super().__init__(code)


@dataclass(frozen=True)
class ReleaseIdentity:
    version: str
    commit: str

    def __post_init__(self):
        core = r'(?:0|[1-9][0-9]*)'
        identifier = r'(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)'
        pattern = rf'{core}\.{core}\.{core}(?:-{identifier}(?:\.{identifier})*)?'
        if not re.fullmatch(pattern, self.version, flags=re.ASCII) or self.marketing_version == '0.0.0':
            raise ReleaseError('invalid_version')
        if len(self.version) > 128:
            raise ReleaseError('invalid_version')
        if not re.fullmatch('[0-9a-f]{40}', self.commit):
            raise ReleaseError('invalid_commit')

    @property
    def tag(self) -> str:
        return 'v' + self.version

    @property
    def marketing_version(self) -> str:
        return self.version.split('-', 1)[0]


def parse_identity(version: str, commit: str) -> ReleaseIdentity:
    return ReleaseIdentity(version, commit)


def require_distribution_version(identity: ReleaseIdentity) -> ReleaseIdentity:
    # Current release series requested by the project owner. Local identity
    # inspection still accepts historical prerelease fixtures.
    if not re.fullmatch(r'0\.1\.(?:0|[1-9][0-9]*)',identity.version):
        raise ReleaseError('stable_0_1_x_version_required')
    return identity


def candidate_tag(identity: ReleaseIdentity, attempt: str) -> str:
    require_distribution_version(identity)
    if not isinstance(attempt,str) or not re.fullmatch('[A-Za-z0-9][A-Za-z0-9-]{0,63}',attempt):
        raise ReleaseError('invalid_candidate_attempt')
    return 'sluice-candidate/'+identity.version+'/'+identity.commit+'-'+attempt


def parse_candidate_tag(tag: str, commit: str) -> ReleaseIdentity:
    if not isinstance(tag,str):raise ReleaseError('candidate_reference_invalid')
    match=re.fullmatch(r'sluice-candidate/(0\.1\.(?:0|[1-9][0-9]*))/([0-9a-f]{40})-([A-Za-z0-9][A-Za-z0-9-]{0,63})',tag)
    if not match or match[2]!=commit:raise ReleaseError('candidate_reference_invalid')
    return require_distribution_version(parse_identity(match[1],commit))


def build_identity(env, commit=None) -> ReleaseIdentity:
    """Resolve the archive identity from a hosted build context.

    The packaging helper and the Xcode script phase receive the candidate tag
    and SHA explicitly. Legacy CI variables are not inferred here, so
    a job that lacks the hosted inputs fails instead of building a different
    commit.
    """
    tag=env.get('SLUICE_CANDIDATE_TAG','');reference=env.get('CI_GIT_REF','')
    if not tag and reference.startswith('refs/tags/'):tag=reference[len('refs/tags/'):]
    commit=commit or env.get('SLUICE_CANDIDATE_SHA') or env.get('RELEASE_COMMIT','')
    if tag.startswith('sluice-candidate/'):
        identity=parse_candidate_tag(tag,commit)
        if reference and reference!='refs/tags/'+tag:raise ReleaseError('candidate_reference_invalid')
        if env.get('RELEASE_VERSION',identity.version)!=identity.version:raise ReleaseError('candidate_version_mismatch')
        return identity
    return parse_identity(env.get('RELEASE_VERSION') or tag.removeprefix('v'),commit)


if __name__=='__main__':
    import os,sys
    print(build_identity(os.environ,sys.argv[1] if len(sys.argv)>1 else None).version)
