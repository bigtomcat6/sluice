import unittest
from scripts.release.contract import ReleaseError, parse_identity


class ContractTests(unittest.TestCase):
    def test_candidate_reference_binds_version_source_and_attempt(self):
        from scripts.release.contract import candidate_tag,parse_candidate_tag,build_identity
        identity=parse_identity('0.1.19','a'*40)
        tag=candidate_tag(identity,'12345')
        self.assertEqual(tag,'sluice-candidate/0.1.19/'+'a'*40+'-12345')
        self.assertEqual(parse_candidate_tag(tag,identity.commit),identity)
        self.assertEqual(build_identity({'SLUICE_CANDIDATE_TAG':tag,'SLUICE_CANDIDATE_SHA':identity.commit}),identity)
        for invalid in ['v0.1.19',tag+'\n',tag.replace('0.1.19','0.2.0'),tag.replace('12345','../bad')]:
            with self.subTest(tag=invalid),self.assertRaises(ReleaseError):parse_candidate_tag(invalid,identity.commit)
        with self.assertRaises(ReleaseError):parse_candidate_tag(tag,'b'*40)
        with self.assertRaises(ReleaseError):build_identity({'SLUICE_CANDIDATE_TAG':tag,'RELEASE_VERSION':'0.1.20','SLUICE_CANDIDATE_SHA':identity.commit})
        with self.assertRaises(ReleaseError):build_identity({'SLUICE_CANDIDATE_TAG':tag,'CI_GIT_REF':'refs/tags/v0.1.19','SLUICE_CANDIDATE_SHA':identity.commit})

    def test_distribution_policy_requires_stable_0_1_patch_versions(self):
        from scripts.release.contract import require_distribution_version
        for version in ['0.1.0','0.1.1','0.1.123']:
            identity=parse_identity(version,'a'*40)
            self.assertEqual(require_distribution_version(identity),identity)
        for version in ['0.1.0-beta.1','0.1.1-rc.1','0.2.0','1.0.0']:
            with self.assertRaisesRegex(ReleaseError,'stable_0_1_x_version_required'):
                require_distribution_version(parse_identity(version,'a'*40))

    def test_prerelease_retains_full_identity_and_numeric_marketing_version(self):
        identity = parse_identity('0.1.0-beta.1', 'a' * 40)
        self.assertEqual(identity.tag, 'v0.1.0-beta.1')
        self.assertEqual(identity.marketing_version, '0.1.0')

    def test_rejects_ambiguous_or_unsafe_versions(self):
        for version in ['0.0.0', 'v1.0.0', '01.0.0', '1.0', '1.0.0+meta',
                        '1.0.0-01', '1.0.0-α', '1.0.0;id', '1.0.0\n', '1.0.0-']:
            with self.subTest(version=version), self.assertRaises(ReleaseError):
                parse_identity(version, 'a' * 40)

    def test_rejects_incomplete_or_unsafe_commit(self):
        for commit in ['', 'a'*39, 'A'*40, 'z'*40, 'a'*40+'\n', '$(id)']:
            with self.subTest(commit=commit), self.assertRaises(ReleaseError):
                parse_identity('1.0.0', commit)
