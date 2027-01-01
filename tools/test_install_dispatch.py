"""Misplaced delegated commands must never enter ordinary local installation."""
import sys
import unittest
from unittest.mock import patch
import install
sys.path.insert(0,str(install.ROOT/'tools'/'evaluation'))

class DispatchTests(unittest.TestCase):
    def test_misplaced_subcommands_reject_before_config_or_effects(self):
        for command in ('supply-chain','build-foundation','registry-node','release-target','initial-runtime'):
            with self.subTest(command=command),patch.object(install.install_config,'resolve') as resolve,patch.object(install,'tools') as tools,patch.object(install,'run') as run:
                with self.assertRaisesRegex(ValueError,'first argument'):
                    install.main(['--cluster','fixture',command])
                resolve.assert_not_called();tools.assert_not_called();run.assert_not_called()

    def test_eval_dispatches_to_the_evaluation_kit_before_any_installer_step(self):
        import kit
        with patch.object(kit,'main',return_value=0) as main,patch.object(install.install_config,'resolve') as resolve,patch.object(install,'tools') as tools,patch.object(install,'run') as run:
            self.assertEqual(install.main(['eval','--config','eval.json','--check']),0)
        main.assert_called_once_with(['--config','eval.json','--check'])
        resolve.assert_not_called();tools.assert_not_called();run.assert_not_called()

if __name__=='__main__':unittest.main()
