import datetime
import unittest
from scripts.release.orchestrate import _date
from scripts.release.contract import ReleaseError


class CloudDateTests(unittest.TestCase):
    def test_apple_variable_fractional_precision_on_xcode_python(self):
        base=datetime.datetime(2026,10,30,7,18,51,tzinfo=datetime.timezone.utc).timestamp()
        for fraction in ['', '1', '44', '279', '1234', '12345', '123456']:
            with self.subTest(fraction=fraction):
                suffix='.'+fraction if fraction else ''
                self.assertAlmostEqual(_date('2026-10-30T07:18:51'+suffix+'Z'),base+(float('0.'+fraction) if fraction else 0),places=5)
        self.assertEqual(_date('2026-10-30T08:18:51.1+01:00'),_date('2026-10-30T07:18:51.1Z'))

    def test_invalid_or_unzoned_dates_remain_refused(self):
        for value in [None, 1, '', '2026-10-30', '2026-10-30T07:18:51', '2026-13-30T07:18:51Z', '2026-10-30T07:18:51.1234567Z']:
            with self.subTest(value=value):
                with self.assertRaisesRegex(ReleaseError,'cloud_date_invalid'):_date(value)
