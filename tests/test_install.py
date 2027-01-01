"""Standalone installation never replaces unrelated files or enables the lane."""
import json
import os
import shutil
from pathlib import Path
import subprocess
import sys
import tempfile
import tomllib
import unittest

ROOT=Path(__file__).resolve().parents[1]

class InstallTests(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.home=Path(self.tmp.name).resolve()
        self.env={**os.environ,'HOME':str(self.home),'CODEX_HOME':str(self.home/'.codex'),
            'HC_CONTROL_FILE':str(self.home/'control.json'),'HC_SPOOL':str(self.home/'spool'),
            'HC_RECEIPT_KEY_FILE':str(self.home/'receipt-key')}
    def run_tool(self,file,*args,ok=True):
        p=subprocess.run([sys.executable,str(ROOT/file),*args],env=self.env,capture_output=True,text=True,timeout=60)
        self.assertEqual(p.returncode==0,ok,p.stderr)
        return p
    def test_install_toggle_and_uninstall_preserve_user_content(self):
        instructions=self.home/'.claude/CLAUDE.md'
        instructions.parent.mkdir();instructions.write_text('# Personal instructions\n')
        self.run_tool('install.py')
        self.assertTrue((self.home/'bin/copilot-toggle').is_symlink())
        self.assertTrue(instructions.read_text().startswith('# Personal instructions\n'))
        self.assertEqual(json.loads((self.home/'.claude.json').read_text()), {})
        self.run_tool('toggle.py','on')
        config=json.loads((self.home/'.claude.json').read_text())
        self.assertIn('human-copilot',config['mcpServers'])
        self.assertTrue(json.loads((self.home/'control.json').read_text())['enabled'])
        self.run_tool('install.py',ok=False)
        self.run_tool('toggle.py','off')
        self.assertFalse(json.loads((self.home/'control.json').read_text())['enabled'])
        self.run_tool('install.py','--uninstall')
        self.assertFalse((self.home/'bin/copilot-toggle').exists())
        self.assertTrue(instructions.read_text().startswith('# Personal instructions\n'))
    def test_unrelated_destination_refuses_before_any_configuration_write(self):
        target=self.home/'bin/copilot-tui';target.parent.mkdir();target.write_text('keep me')
        self.run_tool('install.py',ok=False)
        self.assertEqual(target.read_text(),'keep me')
        self.assertFalse((self.home/'.claude').exists())
    def checkout(self,name):
        copy=self.home/name
        shutil.copytree(ROOT,copy,ignore=shutil.ignore_patterns('.git','__pycache__','tests'))
        return copy
    def commands(self):
        claude=json.loads((self.home/'.claude.json').read_text())['mcpServers']['human-copilot']
        codex=tomllib.loads((self.home/'.codex/config.toml').read_text())['mcp_servers']['human-copilot']
        return claude['command'],codex['command']
    def cycle(self,root):
        self.run_tool(root/'toggle.py','on');self.run_tool(root/'toggle.py','off')
    def test_reinstall_from_a_new_folder_registers_the_new_server(self):
        for leave in ('deleted','uninstalled'):
            with self.subTest(old=leave):
                old,new=self.checkout('old-'+leave),self.checkout('new-'+leave)
                self.run_tool(old/'install.py');self.cycle(old)
                if leave=='deleted':shutil.rmtree(old)
                else:self.run_tool(old/'install.py','--uninstall')
                self.run_tool(new/'install.py')
                self.assertEqual((self.home/'bin/copilot-toggle').resolve(),new/'toggle.py')
                self.run_tool(new/'toggle.py','on')
                self.assertEqual(self.commands(),(str(new/'server.py'),)*2)
                self.run_tool(new/'toggle.py','off')
                self.run_tool(new/'install.py','--uninstall')
    def test_folder_moved_while_on_is_repaired_by_on(self):
        old=self.checkout('old');self.run_tool(old/'install.py');self.run_tool(old/'toggle.py','on')
        new=old.rename(self.home/'moved')
        self.run_tool(new/'toggle.py','on')
        self.assertEqual(self.commands(),(str(new/'server.py'),)*2)
    def test_customized_command_survives_reinstall(self):
        old,new=self.checkout('old'),self.checkout('new')
        self.run_tool(old/'install.py');self.cycle(old)
        custom={'command':'/opt/wrap/run-copilot','args':['x'],'env':{'A':'1'}}
        (self.home/'.local/state/human-copilot/registration.json').write_text(json.dumps(custom))
        shutil.rmtree(old)
        self.run_tool(new/'install.py');self.run_tool(new/'toggle.py','on')
        self.assertEqual(json.loads((self.home/'.claude.json').read_text())['mcpServers']['human-copilot'],custom)
    def test_links_of_an_existing_checkout_are_not_taken_over(self):
        old,new=self.checkout('old'),self.checkout('new')
        self.run_tool(old/'install.py')
        self.run_tool(new/'install.py',ok=False)
        self.assertEqual((self.home/'bin/copilot-toggle').resolve(),old/'toggle.py')
    def test_symlinked_user_files_stay_symlinks(self):
        dotfiles=self.home/'dotfiles';dotfiles.mkdir()
        links={'.claude/CLAUDE.md':'# Personal instructions\n','.claude.json':'{}\n',
               '.codex/config.toml':'model = "x"\n','.codex/AGENTS.md':'# Mine\n'}
        for name,text in links.items():
            kept=dotfiles/name.replace('/','-');kept.write_text(text)
            (self.home/name).parent.mkdir(exist_ok=True);(self.home/name).symlink_to(kept)
        self.run_tool('install.py');self.run_tool('toggle.py','on')
        for name in links:
            kept=dotfiles/name.replace('/','-')
            self.assertEqual((self.home/name).readlink(),kept)
            self.assertIn('human-copilot',kept.read_text())
        self.run_tool('toggle.py','off')
        self.assertTrue((self.home/'.claude/CLAUDE.md').is_symlink())
        self.assertTrue((dotfiles/'.claude-CLAUDE.md').read_text().startswith('# Personal instructions\n'))
        self.assertEqual(list(dotfiles.glob('*.tmp-hc-*')),[])

if __name__=='__main__':unittest.main()
