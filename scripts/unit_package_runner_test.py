#!/usr/bin/env python3
"""Exercise the unit sweep's real fan-out with an isolated fake Go tool."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest


class UnitPackageRunnerTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        scripts = self.root / 'scripts'
        scripts.mkdir()
        source = Path(__file__).resolve().parent
        for name in ('test-local-parallel', 'test-go-test-shard', 'go-test-observable',
                     'test-gitconfig-path', 'push-gate-lock-lib.sh', 'lib'):
            target = source / name
            if target.is_dir():
                shutil.copytree(target, scripts / name)
            else:
                shutil.copy2(target, scripts / name)
        self.bin = self.root / 'bin'
        self.bin.mkdir()
        self.calls = self.root / 'calls'
        self.calls.mkdir()
        fake = self.bin / 'go'
        fake.write_text('''#!/usr/bin/env python3
import json, os, pathlib, sys
root = pathlib.Path(__file__).resolve().parent.parent
args = sys.argv[1:]
if args[0] == 'env':
    print(root)
elif args[0] == 'list':
    if (root / 'list-fail').exists():
        print('broken package enumeration', file=sys.stderr)
        sys.exit(19)
    extra = root / 'list-extra'
    if extra.exists():
        print(extra.read_text(), end='')
    print('github.com/gastownhall/gascity/internal/config')
    if './internal/config' not in args:
        print('github.com/gastownhall/gascity/cmd/gc')
elif args[0] == 'test':
    if '-list' in args:
        print('\\n'.join(['TestAlpha', 'TestBeta', 'TestGamma', 'TestDelta',
                          'ExampleUsage', 'FuzzInput']))
    else:
        (root / 'calls' / str(os.getpid())).write_text(json.dumps(dict(args=args, env=dict(os.environ))))
        print(json.dumps(dict(Action='pass', Package='fixture', Elapsed=0.01)))
        if (root / 'test-fail').exists() and '-run' in args:
            sys.exit(23)
else:
    sys.exit(99)
''')
        fake.chmod(0o755)
        self.env = dict(os.environ, PATH=f'{self.bin}:{os.environ["PATH"]}',
                        HOME=str(self.root), TMPDIR=str(self.root),
                        GC_TEST_NO_SLICE='1', GC_TEST_NO_ORPHAN_SWEEP='1', GC_PUSH_GATE_NO_CAP='1',
                        LOCAL_TEST_JOBS='2', CMD_GC_PROCESS_TOTAL='2',
                        GO_TEST_TIMEOUT='37m', SYS_USR_CGO_FALLBACK='0',
                        ANTHROPIC_API_KEY='fixture-only', ZCODE_MODEL='fixture-model',
                        GC_AGENT='must-not-reach-tests', GC_DOLT_PORT='1',
                        BEADS_DOLT_SERVER_PORT='2',
                        OBSERVABLE_TEST_LOG=str(self.root / 'tests.jsonl'))

    def run_sweep(self, *packages):
        return subprocess.run([str(self.root / 'scripts/test-local-parallel'), 'unit', *packages],
                              env=self.env, text=True, capture_output=True, timeout=60)

    def records(self):
        return [json.loads(p.read_text()) for p in self.calls.iterdir()]

    def test_full_sweep_covers_every_test_once_with_bounded_jobs(self):
        run = self.run_sweep('./...')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertIn('LOCAL_TEST_JOBS=2 inner_p=1', run.stdout)
        records = self.records()
        self.assertEqual(len(records), 3)
        core = [r for r in records if '-run' not in r['args']]
        self.assertEqual(len(core), 1)
        self.assertIn('github.com/gastownhall/gascity/internal/config', core[0]['args'])
        self.assertNotIn('github.com/gastownhall/gascity/cmd/gc', core[0]['args'])
        selected = []
        for r in records:
            self.assertIn('-count=1', r['args'])
            self.assertEqual(r['args'][r['args'].index('-timeout') + 1], '37m')
            self.assertEqual(r['env']['GC_FAST_UNIT'], '1')
            self.assertTrue(r['env']['GOFLAGS'].endswith('-p=1'))
            self.assertEqual(r['env']['SHELL'], '/bin/sh')
            self.assertEqual(r['env']['ANTHROPIC_API_KEY'], 'fixture-only')
            self.assertEqual(r['env']['ZCODE_MODEL'], 'fixture-model')
            self.assertEqual(r['env']['GIT_CONFIG_NOSYSTEM'], '1')
            for key in ('GC_AGENT', 'GC_DOLT_PORT', 'BEADS_DOLT_SERVER_PORT'):
                self.assertNotIn(key, r['env'])
            if '-run' in r['args']:
                selected += r['args'][r['args'].index('-run') + 1][2:-2].split('|')
        self.assertCountEqual(selected, ['TestAlpha', 'TestBeta', 'TestGamma', 'TestDelta',
                                         'ExampleUsage', 'FuzzInput'])
        self.assertEqual(len(list(self.root.glob('tests-*.jsonl'))), 3)

    def core_shards(self):
        prefix = 'github.com/gastownhall/gascity/'
        return sorted([a[len(prefix):] for a in r['args'] if a.startswith(prefix)]
                      for r in self.records() if '-run' not in r['args'])

    def test_core_sweep_is_sharded_round_robin(self):
        # Listed out of order: the split is over the sorted package list.
        (self.root / 'list-extra').write_text(''.join(
            f'github.com/gastownhall/gascity/internal/{name}\n' for name in ('e', 'b', 'd', 'a')))
        self.env['UNIT_CORE_TOTAL'] = '2'
        run = self.run_sweep('./...')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertIn('LOCAL_TEST_JOBS=2 inner_p=1', run.stdout)
        self.assertEqual(self.core_shards(), [['internal/a', 'internal/config', 'internal/e'],
                                              ['internal/b', 'internal/d']])
        # Queued before the cmd/gc shards, each with its own log.
        self.assertLess(run.stdout.index('[unit-core-1-of-2] start'),
                        run.stdout.index('[unit-cmd-gc-1-of-2] start'))
        self.assertEqual(sorted(p.name for p in self.root.glob('tests-unit-core-*.jsonl')),
                         ['tests-unit-core-1-of-2.jsonl', 'tests-unit-core-2-of-2.jsonl'])

    def test_core_shards_never_outnumber_packages(self):
        # A shard without packages would make go test run the current directory.
        (self.root / 'list-extra').write_text('github.com/gastownhall/gascity/internal/a\n')
        self.env['UNIT_CORE_TOTAL'] = '7'
        run = self.run_sweep('./internal/config')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertEqual(self.core_shards(), [['internal/a'], ['internal/config']])

    def test_scoped_sweep_does_not_add_cmd_gc(self):
        run = self.run_sweep('./internal/config')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertEqual(len(self.records()), 1)
        self.assertNotIn('-run', self.records()[0]['args'])

    def test_cmd_gc_only_has_no_core_sweep(self):
        # go list supplies canonical import paths, including for relative selectors.
        fake = self.bin / 'go'
        fake.write_text(fake.read_text().replace(
            "    print('github.com/gastownhall/gascity/internal/config')",
            "    if './cmd/gc' not in args: print('github.com/gastownhall/gascity/internal/config')"))
        run = self.run_sweep('./cmd/gc')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertEqual(len(self.records()), 2)
        self.assertTrue(all('-run' in r['args'] for r in self.records()))

    def test_enumeration_failure_is_not_an_empty_pass(self):
        (self.root / 'list-fail').touch()
        run = self.run_sweep('./...')
        self.assertNotEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertIn('broken package enumeration', run.stderr)
        self.assertEqual(self.records(), [])

    def test_unit_sweep_without_provider_inputs(self):
        for name in list(self.env):
            if name.startswith(('ANTHROPIC_', 'CLAUDE_CODE_', 'ZCODE_')) or name in ('OLLAMA_API_KEY', 'XIAOMI_API_KEY'):
                del self.env[name]
        run = self.run_sweep('./internal/config')
        self.assertEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertEqual(len(self.records()), 1)

    def test_empty_enumeration_fails_closed(self):
        fake = self.bin / 'go'
        fake.write_text(fake.read_text().replace(
            "elif args[0] == 'list':", "elif args[0] == 'list':\n    sys.exit(0)"))
        run = self.run_sweep('./...')
        self.assertNotEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertIn('returned no packages', run.stderr)
        self.assertEqual(self.records(), [])

    def test_failed_shard_fails_the_sweep(self):
        (self.root / 'test-fail').touch()
        run = self.run_sweep('./...')
        self.assertNotEqual(run.returncode, 0, run.stdout + run.stderr)
        self.assertIn('FAILED (exit 23)', run.stderr)


if __name__ == '__main__':
    unittest.main()
