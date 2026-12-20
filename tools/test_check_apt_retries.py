#!/usr/bin/env python3
"""Tests for the apt retry rules of image builds and CI (issue #1392)."""
import io
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import textwrap
import time
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_apt_retries as lint  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]

BASE = 'FROM ubuntu:noble\n'
CONFIG = "RUN printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf.d/80retries\n"
INSTALL = 'RUN apt-get update && apt-get install -y --no-install-recommends curl\n'
JOB = 'build:\n  runs-on: ubuntu-latest\n  steps:\n'
STEP_INSTALL = '    - run: sudo apt-get update && sudo apt-get install -y curl\n'
STEP_CONFIG = "    - run: printf 'Acquire::Retries \"5\";' | sudo tee /etc/apt/apt.conf.d/80retries\n"


def workflow(jobs):
    return 'name: t\non: [pull_request]\njobs:\n' + textwrap.indent(textwrap.dedent(jobs), '  ')


class Repository:
    def __init__(self, files):
        self.directory = tempfile.mkdtemp()
        self.root = Path(self.directory)
        for name, text in files.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def __enter__(self):
        return self.root

    def __exit__(self, *_):
        shutil.rmtree(self.directory)


def findings(files):
    with Repository(files) as root:
        return lint.check(root)


class RepositoryRules(unittest.TestCase):
    def test_repository_files_pass(self):
        self.assertEqual(lint.check(ROOT), [])


class ContainerfileRules(unittest.TestCase):
    def test_apt_get_without_retries_fails(self):
        found = findings({'images/tool/Containerfile': BASE + INSTALL})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][0], 'images/tool/Containerfile')
        self.assertEqual(found[0][1], 2)
        self.assertIn('Acquire::Retries', found[0][2])

    def test_continued_run_instructions_are_checked(self):
        found = findings({'Containerfile': BASE + 'RUN apt-get update \\\n    && apt-get install -y curl\n'})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][1], 2)

    def test_retries_configured_in_the_stage_pass(self):
        snippet_first = BASE + CONFIG + INSTALL
        same_instruction = (BASE + "RUN printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf.d/80retries "
                            '\\\n    && apt-get update && apt-get install -y curl\n')
        inline_option = ("RUN apt-get -o 'Acquire::Retries=5' update "
                         "&& apt-get -o 'Acquire::Retries=5' install -y curl\n")
        for text in (snippet_first, same_instruction, BASE + inline_option):
            self.assertEqual(findings({'Containerfile': text}), [], text)

    def test_inline_option_covers_only_its_own_command(self):
        # apt-get -o is per-invocation: it does not configure the stage, and
        # another command segment on the same line needs its own option.
        second_bare = "RUN apt-get -o 'Acquire::Retries=5' update && apt-get install -y curl\n"
        self.assertEqual(len(findings({'Containerfile': BASE + second_bare})), 1)
        later_run = "RUN apt-get -o 'Acquire::Retries=5' install -y curl\nRUN apt-get install -y jq\n"
        self.assertEqual(len(findings({'Containerfile': BASE + later_run})), 1)

    def test_inline_option_does_not_cover_with_deps(self):
        # install --with-deps runs apt inside the Playwright driver; only a
        # persistent config write reaches it, not another command's -o.
        body = "RUN apt-get -o 'Acquire::Retries=5' update && cli.js install --with-deps chromium\n"
        self.assertEqual(len(findings({'Containerfile': BASE + body})), 1)

    def test_inline_option_in_the_same_command_does_not_cover_with_deps(self):
        # -o cannot reach the apt run inside the Playwright driver
        body = "RUN cli.js install --with-deps -o 'Acquire::Retries=5' chromium\n"
        self.assertEqual(len(findings({'Containerfile': BASE + body})), 1)

    def test_echoing_the_setting_without_an_apt_conf_write_configures_nothing(self):
        # Printing Acquire::Retries is not writing it into apt.conf(.d): later
        # apt commands are still uncovered.
        echoed = "RUN echo 'Acquire::Retries \"5\";'\n" + INSTALL
        self.assertEqual(len(findings({'Containerfile': BASE + echoed})), 1)
        same_line = "RUN echo 'Acquire::Retries \"5\";' && apt-get install -y curl\n"
        self.assertEqual(len(findings({'Containerfile': BASE + same_line})), 1)

    def test_a_real_apt_conf_d_write_configures_the_stage(self):
        write = "RUN echo 'Acquire::Retries \"5\";' > /etc/apt/apt.conf.d/99retry\n" + INSTALL
        self.assertEqual(findings({'Containerfile': BASE + write}), [])
        tee = "RUN echo 'Acquire::Retries \"5\";' | tee /etc/apt/apt.conf\n" + INSTALL
        self.assertEqual(findings({'Containerfile': BASE + tee}), [])

    def test_config_after_the_install_does_not_cover_it(self):
        self.assertEqual(len(findings({'Containerfile': BASE + INSTALL + CONFIG})), 1)
        same_line = BASE + "RUN apt-get install -y curl && printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf.d/r\n"
        self.assertEqual(len(findings({'Containerfile': same_line})), 1)

    def test_every_stage_needs_its_own_config(self):
        uncovered = BASE + CONFIG + INSTALL + 'FROM ubuntu:noble AS second\n' + INSTALL
        found = findings({'Containerfile': uncovered})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][1], 5)
        covered = BASE + CONFIG + INSTALL + 'FROM ubuntu:noble AS second\n' + CONFIG + INSTALL
        self.assertEqual(findings({'Containerfile': covered}), [])

    def test_playwright_install_with_deps_counts_as_apt(self):
        with_deps = 'RUN cli.js install --with-deps chromium\n'
        self.assertEqual(len(findings({'Containerfile': BASE + with_deps})), 1)
        self.assertEqual(findings({'Containerfile': BASE + CONFIG + with_deps}), [])

    def test_dockerfile_and_template_names_are_checked(self):
        for name in ('Dockerfile', 'sub/Dockerfile.dev', 'tpl/Containerfile.base.j2'):
            self.assertEqual(len(findings({name: BASE + INSTALL})), 1, name)

    def test_comments_and_other_files_are_ignored(self):
        files = {'Containerfile': BASE + '# RUN apt-get install curl\n' + CONFIG + INSTALL,
                 'tools/script.sh': 'apt-get install curl\n'}
        self.assertEqual(findings(files), [])

    def test_a_lowercase_from_stage_needs_its_own_config(self):
        uncovered = BASE + CONFIG + INSTALL + 'from ubuntu:noble AS second\n' + INSTALL
        found = findings({'Containerfile': uncovered})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][1], 5)

    def test_a_from_line_inside_a_heredoc_is_not_a_stage(self):
        body = BASE + CONFIG + "RUN <<EOF\nfrom pathlib import Path\nEOF\n" + INSTALL
        self.assertEqual(findings({'Containerfile': body}), [])

    def test_a_heredoc_body_is_still_checked_for_apt(self):
        body = BASE + "RUN <<EOF\napt-get install -y curl\nEOF\n"
        found = findings({'Containerfile': body})
        self.assertEqual(len(found), 1)
        self.assertIn('Acquire::Retries', found[0][2])

    def test_a_stage_after_a_heredoc_still_resets(self):
        body = BASE + CONFIG + "RUN <<EOF\necho hi\nEOF\n" + 'FROM ubuntu:noble AS second\n' + INSTALL
        found = findings({'Containerfile': body})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][1], 7)

    def test_python_from_imports_in_a_heredoc_start_no_stage(self):
        for line in ('from pathlib import Path', 'from . import x', 'from x import y as z', 'FROM x import y', 'from'):
            body = BASE + CONFIG + 'RUN <<EOF\n%s\nEOF\n' % line + INSTALL
            self.assertEqual(findings({'Containerfile': body}), [], line)

    def test_real_stage_forms_still_reset(self):
        for stage in ('FROM ubuntu:noble', 'from ubuntu:noble AS second', 'FROM --platform=$BUILDPLATFORM x AS b',
                      'FROM  x  as  b  ', '  FROM x AS b'):
            found = findings({'Containerfile': BASE + CONFIG + INSTALL + stage + '\n' + INSTALL})
            self.assertEqual(len(found), 1, stage)

    def test_heredoc_text_never_hides_a_later_stage(self):
        # Shell text a heredoc tracker could misread as an open heredoc
        # (#1453 audit): the next FROM must still start a stage.
        for text in ('RUN echo "a <<b"\n', 'RUN python3 -c "print(1<<x)"\n', 'RUN echo $((1 << N))\n',
                     'RUN <<EOF\necho hi \\\nEOF\n', 'RUN <<END-OF\necho hi\nEND-OF\n',
                     'RUN <<EOF\necho hi\n', 'RUN cat <<< word\n'):
            body = BASE + CONFIG + text + 'FROM ubuntu:noble AS second\n' + INSTALL
            self.assertEqual(len(findings({'Containerfile': body})), 1, text)

    def test_config_with_zero_value_is_reported_as_missing(self):
        zero_config = "RUN printf 'Acquire::Retries \"0\";' > /etc/apt/apt.conf.d/80retries\n" + INSTALL
        found = findings({'Containerfile': BASE + zero_config})
        self.assertEqual(len(found), 1)
        self.assertIn('Acquire::Retries', found[0][2])

    def test_config_with_positive_value_passes(self):
        positive_config = "RUN printf 'Acquire::Retries \"3\";' > /etc/apt/apt.conf.d/80retries\n" + INSTALL
        self.assertEqual(findings({'Containerfile': BASE + positive_config}), [])
        # A digit later on the line (the file name 80retries) is not the value.
        ten = "RUN printf 'Acquire::Retries \"10\";' > /etc/apt/apt.conf.d/80retries\n" + INSTALL
        self.assertEqual(findings({'Containerfile': BASE + ten}), [])

    def test_option_names_are_case_insensitive(self):
        lower_case = "RUN printf 'acquire::retries \"5\";' > /etc/apt/apt.conf.d/80retries\n" + INSTALL
        self.assertEqual(findings({'Containerfile': BASE + lower_case}), [])

        upper_case = BASE + 'RUN apt-get -o ACQUIRE::RETRIES=3 install -y curl\n'
        self.assertEqual(findings({'Containerfile': upper_case}), [])

    def test_inline_zero_retries_do_not_cover(self):
        zero_retries = BASE + 'RUN apt-get -o Acquire::Retries=0 install -y curl\n'
        found = findings({'Containerfile': zero_retries})
        self.assertEqual(len(found), 1)

        # apt keeps the last value given for an option.
        last_two = BASE + 'RUN apt-get -o Acquire::Retries=0 -o Acquire::Retries=2 install -y curl\n'
        self.assertEqual(findings({'Containerfile': last_two}), [])
        last_zero = BASE + 'RUN apt-get -o Acquire::Retries=2 -o Acquire::Retries=0 install -y curl\n'
        self.assertEqual(len(findings({'Containerfile': last_zero})), 1)

    def test_quoted_separators_do_not_end_the_command(self):
        # A `;`, `&&`, `||`, `|` or `#` inside quotes is part of an argument:
        # the last Acquire::Retries after it still wins (#1516 audit).
        for other in ('Dpkg::Options::="abc;def"', "'a && b'", '"a || b"', "'a|b'", '"a #b"',
                      "a\\;b"):
            zero_last = BASE + ('RUN apt-get -o Acquire::Retries=5 -o %s -o Acquire::Retries=0 update\n'
                                % other)
            self.assertEqual(len(findings({'Containerfile': zero_last})), 1, other)
            five_last = BASE + ('RUN apt-get -o Acquire::Retries=0 -o %s -o Acquire::Retries=5 update\n'
                                % other)
            self.assertEqual(findings({'Containerfile': five_last}), [], other)

    def test_unquoted_separators_end_the_command(self):
        # An option after a real command boundary belongs to another command.
        for separator in (';', ' && ', ' || ', ' | ', ' # '):
            line = BASE + 'RUN apt-get -o Acquire::Retries=0 update%secho -o Acquire::Retries=5\n' % separator
            self.assertEqual(len(findings({'Containerfile': line})), 1, separator)
        step = workflow(JOB + '    - run: |\n        sudo apt-get -o Acquire::Retries=0 update\n'
                              '        echo -o Acquire::Retries=5\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': step})), 1)
        # A YAML quote left in the raw workflow text must not carry the
        # command past its line into a later key's text.
        step = workflow(JOB + '    - run: "sudo apt-get -o Acquire::Retries=0 update"\n'
                              '      env:\n        X: "-o Acquire::Retries=5"\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': step})), 1)

    def test_an_inline_zero_overrides_the_config_files(self):
        found = findings({'Containerfile': BASE + CONFIG + 'RUN apt-get -o acquire::retries=0 install -y curl\n'})
        self.assertEqual(len(found), 1)
        self.assertEqual(findings({'Containerfile': BASE + CONFIG + 'RUN apt-get -o Acquire::Retries=2 install\n'}), [])

    def test_a_trailing_comment_is_not_part_of_the_command(self):
        found = findings({'Containerfile': BASE + 'RUN apt-get install -y curl # -o Acquire::Retries=3\n'})
        self.assertEqual(len(found), 1)

    def test_values_are_read_as_apt_reads_numbers(self):
        # Only a plain decimal from 1 to 2147483647 counts (#1516 round 15):
        # zero forms are zero, an oversized value wraps in apt's C int
        # (4294967296 reads as 0), a no-break space is not C whitespace,
        # and signed, hex, octal or blank-led forms are refused (fail
        # closed, though apt reads 0x2, 05, +3 and ' 5' as positive).
        for value, configured in (('+0', False), ('-1', False), ('0x0', False), ('08', False),
                                  (' 0', False), (' -1', False), ('4294967296', False), ('2147483648', False),
                                  ('\u00a05', False), ('0x2', False), ('05', False), ('+3', False), (' 5', False),
                                  ('10', True), ('5', True), ('2147483647', True)):
            inline = BASE + 'RUN apt-get -o Acquire::Retries=%s install -y curl\n' % value
            self.assertEqual(findings({'Containerfile': inline}) == [], configured, value)
            written = "RUN printf 'Acquire::Retries \"%s\";' > /etc/apt/apt.conf.d/80retries\n" % value
            self.assertEqual(findings({'Containerfile': BASE + written + INSTALL}) == [], configured, value)

    def test_an_inline_value_is_read_as_the_shell_passes_it(self):
        # `'1'0` and `"1"0` reach apt as 10: covered. `" 0"5` reaches it as
        # ` 05`, which apt reads as five but this scan refuses (a blank and
        # a leading zero, round 15).
        for value in ("'1'0", '"1"0'):
            line = BASE + 'RUN apt-get -o Acquire::Retries=%s install -y curl\n' % value
            self.assertEqual(findings({'Containerfile': line}), [], value)
        for value in ('" 0"5', '" 0"\\5'):
            line = BASE + 'RUN apt-get -o Acquire::Retries=%s install -y curl\n' % value
            self.assertEqual(len(findings({'Containerfile': line})), 1, value)
        # A literal `0%`, a single-quoted `'0$N'` and a whole quoted zero are
        # zero; an unquoted expansion cannot be read, so it is rejected too.
        for option in ('Acquire::Retries=0%', "'Acquire::Retries=0$N'", 'Acquire::Retries=" 0"',
                       'Acquire::Retries=0$N', '"Acquire::Retries=$N"', 'Acquire::Retries=`echo 5`'):
            line = BASE + 'RUN apt-get -o %s install -y curl\n' % option
            self.assertEqual(len(findings({'Containerfile': line})), 1, option)

    def test_a_written_zero_prefix_is_not_proven_positive(self):
        # A printf format after a zero hides the full value: the write is not
        # a retry configuration, nor is a whole quoted zero.
        for written in ("RUN printf 'Acquire::Retries \" 0%s\";' 5 > /etc/apt/apt.conf.d/80retries\n",
                        "RUN printf 'Acquire::Retries \" 0\";' > /etc/apt/apt.conf.d/80retries\n",
                        "RUN printf 'Acquire::Retries \"0\"\\n' > /etc/apt/apt.conf.d/80retries\n"):
            self.assertEqual(len(findings({'Containerfile': BASE + written + INSTALL})), 1, written)

    def test_a_long_blank_run_before_a_value_is_read_in_linear_time(self):
        # The whitespace around '=' and the quotes must not be split between
        # overlapping quantifiers: a printf format after many blanks failed
        # in seconds per thousand spaces.
        written = "RUN printf 'Acquire::Retries" + ' ' * 1500 + "\"%s\";' 3 > /etc/apt/apt.conf.d/80retries\n"
        started = time.monotonic()
        findings({'Containerfile': BASE + written + INSTALL})
        self.assertLess(time.monotonic() - started, 5)

    def test_retry_delay_alone_is_not_configured(self):
        # Acquire::Retries::Delay names another option; it sets no retry count (#1433).
        delay = "RUN printf 'Acquire::Retries::Delay \"true\";' > /etc/apt/apt.conf.d/80retries\n"
        body = BASE + delay + INSTALL
        found = findings({'Containerfile': body})
        self.assertEqual(len(found), 1)
        self.assertIn('Acquire::Retries', found[0][2])

    def test_retry_delay_next_to_retries_passes(self):
        both = ("RUN printf 'Acquire::Retries \"5\"; Acquire::Retries::Delay \"true\";'"
                " > /etc/apt/apt.conf.d/80retries\n")
        body = BASE + both + INSTALL
        self.assertEqual(findings({'Containerfile': body}), [])

    def test_a_longer_option_name_is_not_configured(self):
        longer = "RUN printf 'Acquire::RetriesMax \"5\";' > /etc/apt/apt.conf.d/80retries\n"
        self.assertEqual(len(findings({'Containerfile': BASE + longer + INSTALL})), 1)

    def test_inline_retry_delay_option_does_not_cover(self):
        body = BASE + 'RUN apt-get -o Acquire::Retries::Delay=true install -y curl\n'
        found = findings({'Containerfile': body})
        self.assertEqual(len(found), 1)
        self.assertIn('Acquire::Retries', found[0][2])

    def test_leading_zero_value_is_refused(self):
        # apt reads "05" as five (octal), but only a plain decimal counts
        # (#1516 round 15): refused rather than modelled.
        body = BASE + "RUN printf 'Acquire::Retries \"05\";' > /etc/apt/apt.conf.d/80retries\n" + INSTALL
        self.assertEqual(len(findings({'Containerfile': body})), 1)


class WorkflowRules(unittest.TestCase):
    def test_step_without_retries_fails(self):
        found = findings({'.github/workflows/w.yml': workflow(JOB + STEP_INSTALL)})
        self.assertEqual(len(found), 1)
        self.assertIn('job build', found[0][2])

    def test_config_in_an_earlier_step_or_line_covers_the_job(self):
        same_step = ('    - run: |\n'
                     "        printf 'Acquire::Retries \"5\";' | sudo tee /etc/apt/apt.conf.d/80retries\n"
                     '        sudo apt-get install -y curl\n')
        inline_option = "    - run: sudo apt-get -o 'Acquire::Retries=3' install -y curl\n"
        for body in (STEP_CONFIG + STEP_INSTALL, same_step, inline_option):
            self.assertEqual(findings({'.github/workflows/w.yml': workflow(JOB + body)}), [], body)

    def test_inline_option_in_an_earlier_step_does_not_configure_the_job(self):
        steps = ("    - run: sudo apt-get -o 'Acquire::Retries=5' install -y curl\n"
                 '    - run: sudo apt-get install -y jq\n')
        self.assertEqual(len(findings({'.github/workflows/w.yml': workflow(JOB + steps)})), 1)
        same_step = ('    - run: |\n'
                     "        sudo apt-get -o 'Acquire::Retries=5' update\n"
                     '        sudo apt-get install -y jq\n')
        self.assertEqual(len(findings({'.github/workflows/w.yml': workflow(JOB + same_step)})), 1)

    def test_echoing_the_setting_in_a_step_configures_nothing(self):
        steps = ("    - run: echo 'Acquire::Retries \"5\";'\n" + STEP_INSTALL)
        self.assertEqual(len(findings({'.github/workflows/w.yml': workflow(JOB + steps)})), 1)

    def test_other_jobs_are_not_covered(self):
        second = 'test:\n  runs-on: ubuntu-latest\n  steps:\n' + STEP_INSTALL
        found = findings({'.github/workflows/w.yml': workflow(JOB + STEP_CONFIG + STEP_INSTALL + second)})
        self.assertEqual(len(found), 1)
        self.assertIn('job test', found[0][2])

    def test_composite_action_steps_are_checked(self):
        action = ('name: a\nruns:\n  using: composite\n  steps:\n'
                  '    - run: sudo apt-get install -y curl\n      shell: bash\n')
        found = findings({'.github/actions/a/action.yml': action})
        self.assertEqual(len(found), 1)
        self.assertIn('composite', found[0][2])


# ------------------------------------------------ options as the shell passes them (#1516) ---

SEPARATORS = (';', ' && ', ' || ', ' | ', ' # ')


def shell_covered(script, persistent=False):
    """The reference reading: shlex (posix, operators as punctuation, `#`
    comments) splits the script into commands; the apt-get command is
    covered by its last `-o Acquire::Retries=<n>` option word, or else by a
    persistent configuration."""
    lexer = shlex.shlex(script, posix=True, punctuation_chars='();<>|&\n')
    lexer.whitespace = ' \t\r'
    lexer.whitespace_split = True
    commands, current = [], []
    for token in lexer:
        if token and all(char in '();<>|&\n' for char in token):
            commands.append(current)
            current = []
        else:
            current.append(token)
    commands.append(current)
    results = []
    for words in commands:
        if 'apt-get' not in words:
            continue
        value = None
        rest = words[words.index('apt-get') + 1:]
        for flag, setting in zip(rest, rest[1:]):
            if flag == '-o' and setting.startswith('Acquire::Retries='):
                value = setting.split('=', 1)[1]
        results.append(persistent if value is None else int(value) > 0)
    return all(results)


def option_cases():
    """(name, script) pairs: options hidden in another quoted argument, real
    command boundaries and comments, each with the zero first or last."""
    cases = []
    for first, last in (('0', '3'), ('3', '0')):
        for quote in ("'", '"'):
            for separator in SEPARATORS:
                cases.append(('embedded %s%s%s %s/%s' % (quote, separator.strip(), quote, first, last),
                              'apt-get -o Acquire::Retries=%s -o %sFoo=x%s-o Acquire::Retries=%s suffix%s update'
                              % (first, quote, separator, last, quote)))
            cases.append(('quoted comment %s %s/%s' % (quote, first, last),
                          'apt-get -o Acquire::Retries=%s -o %sFoo=x # text%s -o Acquire::Retries=%s update'
                          % (first, quote, quote, last)))
        for separator in SEPARATORS:
            cases.append(('boundary %s %s/%s' % (separator.strip(), first, last),
                          'apt-get -o Acquire::Retries=%s update%secho -o Acquire::Retries=%s'
                          % (first, separator, last)))
    return cases


def checker_results(script):
    """(Containerfile covered, workflow `run: |` covered) for one script."""
    image = findings({'Containerfile': BASE + 'RUN ' + script + '\n'}) == []
    step = workflow(JOB + '    - run: |\n        sudo %s\n' % script)
    return image, findings({'.github/workflows/ci.yml': step}) == []


class ShellDifferentialRules(unittest.TestCase):
    """Generated apt commands checked against shlex (#1516 audit): the lint
    must never pass a command the shell runs without retries."""

    def test_no_generated_command_falsely_passes(self):
        cases = option_cases()
        self.assertGreaterEqual(len(cases), 30)
        wrong = []
        for name, script in cases:
            expected = shell_covered(script)
            for where, actual in zip(('Containerfile', 'workflow'), checker_results(script)):
                if actual != expected:
                    wrong.append((where, name, 'false pass' if actual else 'false finding'))
        self.assertEqual(wrong, [])

    def test_audit_findings(self):
        # The second option is Foo: the text inside its quotes is not an
        # option, so the last Acquire::Retries is 0 (#1516 audit 1).
        script = "apt-get -o Acquire::Retries=0 -o 'Foo=x; -o Acquire::Retries=3 suffix' update"
        self.assertEqual(checker_results(script), (False, False))
        # A `#` inside quotes in a block scalar is not a comment: the zero
        # after it still reaches apt (#1516 audit 2).
        step = workflow(JOB + "    - run: |\n        sudo apt-get -o Acquire::Retries=3 -o 'Foo=x # text' "
                              '-o Acquire::Retries=0 update\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': step})), 1)

    def test_review_cases(self):
        # A single `&` starts another command; `--option` is apt's long
        # option; a `-o` inside another option's double quotes is text.
        for script, covered in (('apt-get install -y curl & apt-get -o Acquire::Retries=5 update', False),
                                ('apt-get install -y curl 2>&1 && apt-get -o Acquire::Retries=5 update', False),
                                ('apt-get --option Acquire::Retries=5 update', True),
                                ('apt-get --option=Acquire::Retries=5 update', True),
                                ('apt-get -oAcquire::Retries=5 update', True),
                                ('apt-get -o Acquire::Retries=0 -o "Dpkg::Options::=--force-confold; '
                                 '-o Acquire::Retries=5" install -y curl', False)):
            self.assertEqual(checker_results(script), (covered, covered), script)

    def test_commented_out_writes_configure_nothing(self):
        # A comment that looks like a config write writes nothing (#1516
        # audit round 5): in the same step, in an earlier step, and in a
        # Containerfile line; each control on its own.
        comment = '# Acquire::Retries "3"; > /etc/apt/apt.conf.d/80retries'
        same_step = workflow(JOB + '    - run: |\n        %s\n        sudo apt-get update\n' % comment)
        self.assertEqual(len(findings({'.github/workflows/ci.yml': same_step})), 1)
        earlier = workflow(JOB + '    - run: |\n        %s\n        echo hi\n' % comment + STEP_INSTALL)
        self.assertEqual(len(findings({'.github/workflows/ci.yml': earlier})), 1)
        trailing = workflow(JOB + "    - run: echo hi '#' && echo x # %s\n" % comment[2:] + STEP_INSTALL)
        self.assertEqual(len(findings({'.github/workflows/ci.yml': trailing})), 1)
        image = BASE + 'RUN echo hi %s\n' % comment + INSTALL
        self.assertEqual(len(findings({'Containerfile': image})), 1)
        # Positive control: a real write. A here-document earns no credit
        # (#1516 round 9: only printf or echo with literal arguments does).
        self.assertEqual(findings({'.github/workflows/ci.yml': workflow(JOB + STEP_CONFIG + STEP_INSTALL)}), [])
        heredoc = workflow(JOB + "    - run: |\n        sudo tee /etc/apt/apt.conf.d/80retries <<'EOF'\n"
                                 '        Acquire::Retries "3";\n        EOF\n' + STEP_INSTALL)
        self.assertEqual(len(findings({'.github/workflows/ci.yml': heredoc})), 1)

    def test_option_spellings_never_configure_later_invocations(self):
        # Round 6 (#1516 audit): every spelling of the per-invocation option,
        # next to an unrelated apt.conf path, leaves a later bare apt use
        # uncovered, in a later step and in a later RUN instruction.
        spellings = ('-o Acquire::Retries=3', '-oAcquire::Retries=3', '--option Acquire::Retries=3',
                     '--option=Acquire::Retries=3', '-qo Acquire::Retries=3', '-qoAcquire::Retries=3',
                     '-o=Acquire::Retries=3')
        paths = ('ls /etc/apt/apt.conf.d && ', 'test -f /etc/apt/apt.conf || true; ',
                 'echo /etc/apt/apt.conf.d/80retries > /tmp/list; ', '')
        for spelling in spellings:
            for path in paths:
                first = '%ssudo apt-get %s update' % (path, spelling)
                steps = workflow(JOB + '    - run: %s\n    - run: sudo apt-get install -y curl\n' % first)
                found = findings({'.github/workflows/ci.yml': steps})
                self.assertEqual([line for _, line, _ in found], [8], (spelling, path))
                image = BASE + 'RUN %s\nRUN apt-get install -y curl\n' % first.replace('sudo ', '')
                found = findings({'Containerfile': image})
                self.assertEqual([line for _, line, _ in found], [3], (spelling, path))

    def test_real_config_writes_still_count(self):
        # Positive controls: a redirect, >> and tee write the file.
        for write in ("printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf.d/80retries",
                      "printf 'Acquire::Retries \"5\";' >> /etc/apt/apt.conf.d/80retries",
                      "echo 'Acquire::Retries \"5\";' | sudo tee /etc/apt/apt.conf.d/80retries",
                      "echo 'Acquire::Retries \"5\";' | sudo tee -a /etc/apt/apt.conf"):
            image = BASE + 'RUN %s\n' % write + INSTALL
            self.assertEqual(findings({'Containerfile': image}), [], write)
        # A write of the setting to another file, or of another setting to
        # an apt.conf.d file, configures nothing.
        # A shell's -c script earns nothing by the allowlist (#1516 round 9).
        for write in ("printf 'Acquire::Retries \"5\";' > /tmp/80retries",
                      "sudo sh -c \"echo 'Acquire::Retries 5;' >> /etc/apt/apt.conf.d/80retries\"",
                      "printf 'APT::Snapshot \"x\";' > /etc/apt/apt.conf.d/50snapshot && echo Acquire::Retries=5"):
            self.assertEqual(len(findings({'Containerfile': BASE + 'RUN %s\n' % write + INSTALL})), 1, write)

    def test_grouped_short_options_end_with_o(self):
        # apt reads `-qo X` as -q then -o X: the last value (0) wins.
        for script, covered in (('apt-get -o Acquire::Retries=3 -qo Acquire::Retries=0 update', False),
                                ('apt-get -o Acquire::Retries=3 -qoAcquire::Retries=0 update', False),
                                ('apt-get -o Acquire::Retries=0 -yqo Acquire::Retries=3 update', True),
                                ('apt-get -o Acquire::Retries=3 -qq update', True),
                                ('apt-get -o Acquire::Retries=3 -t Acquire::Retries=0 update', True)):
            self.assertEqual(checker_results(script), (covered, covered), script)

    def test_nested_scripts_and_heredocs_are_read(self):
        for script in ('sh -c "apt-get -o Acquire::Retries=0 update"',
                       'echo "$(apt-get -o Acquire::Retries=0 update)"',
                       'apt-get 2>&1 -o Acquire::Retries=0 update'):
            self.assertEqual(checker_results(script), (False, False), script)
        heredoc = workflow(JOB + "    - run: |\n        bash <<'EOF'\n        apt-get install -y curl\n"
                                 '        EOF\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': heredoc})), 1)
        # An apostrophe in a here-document is data: it opens no quote that
        # would hide the next command's option.
        data = workflow(JOB + "    - run: |\n        cat <<'EOF' > notes\n        don't\n        EOF\n"
                              "        sudo apt-get -o Acquire::Retries=3 install -y curl\n")
        self.assertEqual(findings({'.github/workflows/ci.yml': data}), [])

    def test_unreadable_text_fails_closed(self):
        # An unclosed quote: only a persistent configuration it does not
        # override covers the apt use.
        line = BASE + "RUN apt-get -o Acquire::Retries=3 install 'curl\n"
        self.assertEqual(len(findings({'Containerfile': line})), 1)
        self.assertEqual(findings({'Containerfile': BASE + CONFIG + "RUN apt-get install 'curl\n"}), [])
        # A YAML node outside the decoder's subset that mentions apt.
        flow = workflow(JOB + '    - {run: "sudo apt-get -o Acquire::Retries=3 install -y curl"}\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': flow})), 1)

    def test_decoded_yaml_reaches_the_shell(self):
        # YAML's quotes and folding are undone before the shell reads it.
        for step in ('    - run: "sudo apt-get -o \'Acquire::Retries=3\' install -y curl"\n',
                     "    - run: 'sudo apt-get -o \"Acquire::Retries=3\" install -y curl'\n",
                     '    - run: >\n        sudo apt-get\n        -o Acquire::Retries=3 install -y curl\n',
                     '    - "run": sudo apt-get -o Acquire::Retries=3 install -y curl\n'):
            self.assertEqual(findings({'.github/workflows/ci.yml': workflow(JOB + step)}), [], step)
        # A folded line break joins an option on the next line to the command.
        joined = (STEP_CONFIG + '    - run: >\n        sudo apt-get install -y curl\n'
                                '        -o Acquire::Retries=0\n')
        self.assertEqual(len(findings({'.github/workflows/ci.yml': workflow(JOB + joined)})), 1)


BASH = shutil.which('bash')
# The apt-get stub reads the config as apt does at the moment it runs
# (#1516 round 14): the parts directory (names apt loads, in C order), then
# /etc/apt/apt.conf, each parsed with apt's strictness (`Name value;` and
# `Name { ... };` scopes, // and /* */ comments; extra junk after a value,
# such as `Acquire::Retries 1 "5";`, is a syntax error that stops apt). The
# last Acquire::Retries (any case) wins, -o options on the command line
# last, and strtol(value, 0) must be positive within a C int.
APT_STUB = r'''#!/usr/bin/env python3
import os, re, sys
root = os.environ['APT_ROOT']
SPACE = ' \t\n\v\f\r'  # C isspace: apt does not skip a no-break space
def tokens(text):
    text = re.sub(r'/\*.*?\*/', ' ', text, flags=re.S)
    out, i = [], 0
    while i < len(text):
        c = text[i]
        if c in SPACE:
            i += 1
        elif text.startswith('//', i) or c == '#':
            j = text.find('\n', i)
            i = len(text) if j < 0 else j
            if c == '#':
                raise ValueError('directive')
        elif c == '"':
            j = text.find('"', i + 1)
            if j < 0:
                raise ValueError('quote')
            out.append(('s', text[i + 1:j]))
            i = j + 1
        elif c in '{};':
            out.append((c, c))
            i += 1
        else:
            j = i
            while j < len(text) and text[j] not in SPACE and text[j] not in '{};"':
                j += 1
            out.append(('w', text[i:j]))
            i = j
    return out
def parse(text, values):
    toks, scope, i = tokens(text), [], 0
    while i < len(toks):
        kind, value = toks[i]
        if kind == '}':
            if not scope:
                raise ValueError('close')
            scope.pop()
            i += 1
            if i < len(toks) and toks[i][0] == ';':
                i += 1
            continue
        if kind != 'w':
            raise ValueError('name')
        if i + 1 < len(toks) and toks[i + 1][0] == '{':
            scope.append(value)
            i += 2
            continue
        if i + 2 >= len(toks) or toks[i + 1][0] not in 'sw' or toks[i + 2][0] != ';':
            raise ValueError('Extra junk after value')
        values.append(('::'.join(scope + [value]).lower(), toks[i + 1][1]))
        i += 3
    if scope:
        raise ValueError('open scope')
def positive(value):
    # strtol(value, 0): C whitespace, a sign, then 0x hex, 0 octal or decimal;
    # apt keeps the result in a C int, so anything outside 1..INT_MAX is no
    # positive retry count (4294967296 reads as 0).
    m = re.match(r'[ \t\n\v\f\r]*([+-]?)(0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*)', value)
    if not m:
        return False
    digits = m.group(2)
    number = int(digits, 16) if digits[:2].lower() == '0x' else int(digits, 8) if digits.startswith('0') else int(digits)
    number = -number if m.group(1) == '-' else number
    return 0 < number <= 2147483647
parts = os.path.join(root, 'apt.conf.d')
names = sorted(n for n in os.listdir(parts)
               if re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9_.-]*', n) and ('.' not in n or n.endswith('.conf')))
values, state = [], 'covered'
try:
    for path in [os.path.join(parts, n) for n in names] + [os.path.join(root, 'apt.conf')]:
        if os.path.isfile(path):
            with open(path, encoding='utf-8', errors='replace') as f:
                parse(f.read(), values)
    # $APT_CONFIG names one more file, read after the main one.
    if os.environ.get('APT_CONFIG') and os.path.isfile(os.environ['APT_CONFIG']):
        with open(os.environ['APT_CONFIG'], encoding='utf-8', errors='replace') as f:
            parse(f.read(), values)
    # The command line, in order: -o settings and -c files override the
    # files read so far. Long names match case-insensitively; -o takes the
    # rest of its word (one leading `=` dropped) or the next word
    # verbatim, also at the end of
    # grouped short options.
    args, i = sys.argv[1:], 0
    while i < len(args):
        arg, lower = args[i], args[i].lower()
        setting = config = None
        if lower in ('--option', '--config-file') and i + 1 < len(args):
            i += 1
            setting, config = (args[i], None) if lower == '--option' else (None, args[i])
        elif lower.startswith('--option='):
            setting = arg[len('--option='):]
        elif lower.startswith('--config-file='):
            config = arg[len('--config-file='):]
        elif arg.startswith('-') and not arg.startswith('--'):
            for position, letter in enumerate(arg[1:], 1):
                if letter in 'oct':
                    attached = arg[position + 1:]
                    if attached.startswith('='):
                        attached = attached[1:]  # only an attached suffix drops its `=`
                    elif not attached and i + 1 < len(args):
                        i += 1
                        attached = args[i]
                    if letter == 'o':
                        setting = attached
                    elif letter == 'c':
                        config = attached
                    break
        if setting is not None and '=' in setting:
            name, value = setting.split('=', 1)
            values.append((name.lower(), value))
        if config is not None:
            with open(config, encoding='utf-8', errors='replace') as f:
                parse(f.read(), values)
        i += 1
    retries = [v for k, v in values if k == 'acquire::retries']
    state = 'covered' if retries and positive(retries[-1]) else 'bare'
except (ValueError, OSError):
    state = 'bare'  # apt stops on the syntax error or a missing file: never configured
with open(os.environ['STUB_LOG'], 'a') as log:
    log.write(state + '\n')
'''
WRITES = ("printf 'Acquire::Retries \"5\";\\n' > /etc/apt/apt.conf.d/80retries",
          "printf 'Acquire::Retries \"5\";\\n' | tee /etc/apt/apt.conf > /dev/null")


def guarded_forms(action):
    """The same guarded action in simple, multi-line and grouped forms
    (#1516 audit round 7)."""
    quoted = shlex.quote(action)
    return {
        'simple': action, 'after-or': 'true || %s' % action, 'or-newline': 'true ||\n%s' % action,
        'subshell': '( %s )' % action, 'subshell-lines': '(\n  %s\n)' % action, 'brace': '{ %s; }' % action,
        'brace-lines': '{\n  %s\n}' % action, 'or-subshell': 'true || ( %s )' % action,
        'or-brace': 'true || { :; %s; }' % action, 'if-condition': 'if %s; then true; fi' % action,
        'then-branch': 'if false; then %s; fi' % action, 'then-lines': 'if false; then\n  %s\nfi' % action,
        'else-branch': 'if true; then true; else %s; fi' % action, 'loop-body': 'while false; do %s; done' % action,
        'and-chain': 'true && %s' % action, 'function': 'f() { %s; }' % action,
        'bash-c': 'bash -c %s' % quoted, 'bash-nc': 'bash -nc %s' % quoted, 'echo': 'echo %s' % quoted,
        'and-or-recovered': 'false && %s || true' % action,
        'and-then-more': 'false && %s; true' % action,
        'and-chain-more': 'true && %s\ntrue' % action,
        'substitution-suffix': 'echo $(true) %s' % action,
        'backtick-suffix': 'echo `true` %s' % action,
        'set-n': 'set -n; %s' % action,
        'malformed-list': 'true || echo nope; ; %s' % action,
        # Round 9 (#1516 audit): guarded groups and substitutions, an exit
        # before, and set -n where it never runs or takes nothing.
        'and-brace-more': 'false && { %s; }; true' % action,
        'and-subshell-more': 'false && (%s); true' % action,
        'exit-first': 'exit 0; %s' % action,
        'substitution-and': 'echo "$(false && %s)"' % action,
        'or-set-n': 'true || set -n; %s' % action,
        'subshell-set-n': '(set -n); %s' % action,
        'set-args-n': 'set -- -n; %s' % action,
        # Round 12: a builtin behind a joined and a spaced redirection.
        'exit-joined-redirect': 'exit>/dev/null; %s' % action,
        'exit-spaced-redirect': 'exit >/dev/null; %s' % action,
        'true-joined-redirect': 'true>/dev/null; %s' % action,
        'true-spaced-redirect': 'true >/dev/null; %s' % action,
        # Round 13: chains of adjacent and spaced redirections, and a
        # variable descriptor, before a builtin and before a safe command.
        'exit-chain-adjacent': '2>&1>/dev/null exit; %s' % action,
        'exit-chain-spaced': '2>&1 >/dev/null exit; %s' % action,
        'exit-chain-null-first': '>/dev/null 2>&1 exit; %s' % action,
        'exit-chain-file': '2>&1>x exit; %s' % action,
        'exit-fd-variable': '{fd}>x exit; %s' % action,
        'exit-fd-variable-null': '{fd}>/dev/null exit; %s' % action,
        'true-chain-adjacent': '2>&1>/dev/null true; %s' % action,
        'true-fd-variable': '{fd}>/dev/null true; %s' % action,
        # Round 14: an escaped or empty-quoted descriptor is an argument.
        'exit-escaped-descriptor': 'exit \\2>/dev/null; %s' % action,
        'exit-empty-quoted-descriptor': "exit ''2>/dev/null; %s" % action,
        'true-escaped-descriptor': 'true \\2>/dev/null; %s' % action,
        'true-empty-quoted-descriptor': "true ''2>/dev/null; %s" % action,
    }


ALLOWLIST_FALSE_FINDINGS = {
    'subshell', 'subshell-lines', 'brace', 'brace-lines', 'if-condition',  # a group or compound command
    'bash-c',  # a shell's -c script
    'and-chain', 'and-chain-more',  # after `&&` in a list that is not the last
    'or-set-n', 'subshell-set-n',  # `set -n` that never runs: the prefix stops at the list
}


def bash_covered(*scripts, files=None):
    """The reference: Bash runs each script (`-eo pipefail`) in turn, as
    the steps of a job or the RUN lines of a stage, in one empty directory
    with an apt-get stub that reads the config files as apt loads them at
    the moment it runs; a failing script stops the rest. /etc/apt in the
    scripts names a copy inside the directory (never the host's). None when
    apt-get never ran. files: a dict that receives the main file's bytes."""
    with tempfile.TemporaryDirectory() as directory:
        stubs, root = Path(directory, 'bin'), Path(directory, 'etc', 'apt')
        stubs.mkdir()
        (root / 'apt.conf.d').mkdir(parents=True)
        (stubs / 'apt-get').write_text(APT_STUB)
        (stubs / 'apt-get').chmod(0o755)
        log = Path(directory, 'apt.log')
        for number, script in enumerate(scripts):
            Path(directory, 'step%d.sh' % number).write_text(script.replace('/etc/apt', str(root)) + '\n')
            done = subprocess.run([BASH, '--noprofile', '--norc', '-eo', 'pipefail', 'step%d.sh' % number],
                                  cwd=directory, env={'PATH': '%s:/usr/bin:/bin' % stubs, 'STUB_LOG': str(log),
                                                      'HOME': directory, 'APT_ROOT': str(root)},
                                  stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                  timeout=20)
            if done.returncode:
                break
        if files is not None and (root / 'apt.conf').exists():
            files['apt.conf'] = (root / 'apt.conf').read_bytes()
        if not log.exists():
            return None
        return set(log.read_text().split()) == {'covered'}


def lint_covered(*scripts):
    """Whether the lint passes a job with one `run: |` step per script."""
    step = workflow(JOB + ''.join('    - run: |\n' + ''.join('        %s\n' % line for line in script.split('\n'))
                                  for script in scripts))
    return findings({'.github/workflows/ci.yml': step}) == []


def image_covered(*scripts):
    """Whether the lint passes a stage with one RUN line per script."""
    return findings({'Containerfile': BASE + ''.join('RUN %s\n' % script for script in scripts)}) == []


# Round 10 (#1516 audit), independent axes. Each write fills /etc/apt/apt.conf; the
# reference decides whether apt then runs configured.
WRITE_AXIS = {
    'printf': "printf 'Acquire::Retries \"5\";\\n' > /etc/apt/apt.conf",
    'printf-lower-case': "printf 'acquire::retries \"3\";\\n' > /etc/apt/apt.conf",
    'printf-two-settings': "printf 'Acquire::Retries \"5\"; Acquire::http::Timeout \"60\";\\n' > /etc/apt/apt.conf",
    'echo': "echo 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'tee': "printf 'Acquire::Retries \"5\";\\n' | tee /etc/apt/apt.conf > /dev/null",
    # options and formats: no credit, whatever they emit
    'printf-v': "printf -v cfg 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'printf-dashdash': "printf -- 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'printf-format-drops': "printf '%.0s' 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'printf-format-zero': "printf 'Acquire::Retries \"%s\";' 0 > /etc/apt/apt.conf",
    'printf-format-five': "printf 'Acquire::Retries \"%s\";' 5 > /etc/apt/apt.conf",
    'printf-percent': "printf 'Acquire::Retries \"5\";%%' > /etc/apt/apt.conf",
    'printf-escape-c': "printf 'Acquire::Retries \"5\";\\c' > /etc/apt/apt.conf",
    'printf-zero': "printf 'Acquire::Retries \"0\";' > /etc/apt/apt.conf",
    'printf-later-zero': "printf 'Acquire::Retries \"5\";\\nAcquire::Retries \"0\";\\n' > /etc/apt/apt.conf",
    'echo-n': "echo -n 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'echo-e': "echo -e 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'echo-backslash': "echo 'Acquire::Retries \"5\";\\c' > /etc/apt/apt.conf",
    'echo-scope': "echo 'Acquire { Retries \"0\"; };' > /etc/apt/apt.conf",
    # wrappers around printf: no credit
    'command-printf': "command printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    'builtin-printf': "builtin printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
    # Round 14: an escaped or empty-quoted 1 is an argument, not a
    # descriptor; bare and double-quoted controls.
    'echo-escaped-one': "echo Acquire::Retries \\1>/etc/apt/apt.conf '\"5\";'",
    'echo-empty-quote-one': "echo Acquire::Retries ''1>/etc/apt/apt.conf '\"5\";'",
    'echo-bare-one': "echo Acquire::Retries '\"5\";' 1>/etc/apt/apt.conf",
    'echo-quoted-one': "echo Acquire::Retries \"1\">/etc/apt/apt.conf '\"5\";'",
    # Round 13: a variable descriptor takes the file; standard output does not.
    'printf-fd-variable': "printf 'Acquire::Retries \"5\";\\n' {fd}> /etc/apt/apt.conf",
    'printf-fd-variable-joined': "printf 'Acquire::Retries \"5\";\\n' {fd}>/etc/apt/apt.conf",
    'env-printf': "env printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
}
WRITE_AXIS_CREDITED = {'echo-bare-one', 'printf', 'printf-lower-case', 'printf-two-settings', 'echo', 'tee'}
# Text between a write and the apt use that may change the file, and
# controls that leave it alone.
DISTURB_AXIS = {
    'echo-redirect': 'echo > /etc/apt/apt.conf', 'truncate-redirect': ': > /etc/apt/apt.conf', 'rm': 'rm -f /etc/apt/apt.conf',
    'mv': 'mv /etc/apt/apt.conf moved', 'cp': 'cp /dev/null /etc/apt/apt.conf', 'sed-i': 'sed -i d /etc/apt/apt.conf',
    'truncate': 'truncate -s 0 /etc/apt/apt.conf', 'tee': 'tee /etc/apt/apt.conf < /dev/null',
    'mention-only': 'cat /etc/apt/apt.conf > /dev/null', 'unrelated': 'echo hi',
}
DISTURB_AXIS_INTACT = {'mention-only', 'unrelated'}  # the file stays configured


def _set(value, path):
    return "printf 'Acquire::Retries \"%s\";\\n' > %s" % (value, path)


MAIN = '/etc/apt/apt.conf'
PART = '/etc/apt/apt.conf.d/'
# Round 11 (#1516 audit): two writes in load order, as (first, second);
# apt loads the parts in C order, then the main file; the last value wins.
LOAD_ORDER_AXIS = {
    'main-zero-then-part': (_set(0, MAIN), _set(3, PART + '80retry')),
    'part-then-main-zero': (_set(3, PART + '80retry'), _set(0, MAIN)),
    'later-part-zero-first': (_set(0, PART + '90zero'), _set(3, PART + '80retry')),
    'later-part-zero-after': (_set(3, PART + '80retry'), _set(0, PART + '90zero')),
    'earlier-part-zero-first': (_set(0, PART + '10zero'), _set(3, PART + '80retry')),
    'later-part-zero-then-main': (_set(0, PART + '90zero'), _set(3, MAIN)),
    'ignored-part-zero-first': (_set(0, PART + '90zero.bak'), _set(3, PART + '80retry')),
    # Round 12: apt skips a name that starts with a dot.
    'dot-part-zero-first': (_set(0, PART + '.zzz.conf'), _set(3, PART + '80retry')),
    'dot-part-positive-after-zero': (_set(0, PART + '80retry'), _set(3, PART + '.zzz.conf')),
    'dotted-part-zero-first': (_set(0, PART + 'z.b.conf'), _set(3, PART + '80retry')),
}
LOAD_ORDER_CREDITED = {'earlier-part-zero-first', 'later-part-zero-then-main', 'ignored-part-zero-first',
                       'dot-part-zero-first'}
# Target names: only names apt loads, as absolute paths, earn credit.
TARGET_AXIS = {
    'part-no-extension': PART + '80retry', 'part-conf': PART + '80retry.conf', 'main': MAIN,
    'part-bak': PART + '80retry.bak', 'part-space': "'%s80 retry'" % PART, 'relative-main': './apt.conf',
    'relative-part': 'apt.conf.d/80retry', 'dotdot': '/etc/apt/../apt/apt.conf.d/80retry',
    # Round 12: leading-dot names apt skips, and dotted names it reads.
    'part-hidden-conf': PART + '.hidden.conf', 'part-dot-conf': PART + '.conf', 'part-a-conf': PART + 'a.conf',
    'part-a-b-conf': PART + 'a.b.conf',
}
TARGET_CREDITED = {'part-no-extension', 'part-conf', 'main', 'part-a-conf', 'part-a-b-conf'}
# The apt command's own redirections, and what runs beside it.
OWN_REDIRECT_AXIS = {
    'stdout-to-part': 'apt-get update > %s80retries' % PART,
    'stderr-to-main': 'apt-get update 2> %s' % MAIN,
    'group-redirect': '{ apt-get update; } > %s80retries' % PART,
    'pipe-beside': 'apt-get update | tee %s80retries > /dev/null' % PART,
    'unrelated-redirect': 'apt-get update > /dev/null',
}


# Round 15 (#1516 audit): values as apt reads them (strtol into a C int,
# C whitespace only); only plain decimals from 1 to 2147483647 earn credit.
VALUE_AXIS = ('5', '10', '2147483647', ' 5', '\u00a05', '4294967296', '2147483648', '0x2', '05',
              '+3', '0', '-5', '5 ', '\u00a0')
VALUE_CREDITED = {'5', '10', '2147483647'}
APT_CONFIG = shutil.which('apt-config')
# Round 16 (#1516 audit): a positive -o, then another setting of the same
# name in each long spelling (apt matches long option names
# case-insensitively), attached or separate, and the short spellings.
OPTION_MATRIX = tuple(
    ('-o Acquire::Retries=5 ' + (('%s=Acquire::Retries=%s' if attached else '%s Acquire::Retries=%s')
                                 % (name, value)), value)
    for name in ('--option', '--Option', '--OPTION') for attached in (True, False)
    for value in ('0', '5', '4294967296', '2147483647')
) + (('-o Acquire::Retries=5 -o=Acquire::Retries=0', '0'), ('-o Acquire::Retries=5 -oAcquire::Retries=0', '0'),
     ('-o Acquire::Retries=5 -qo Acquire::Retries=0', '0'), ('-o Acquire::Retries=5 -o acquire::retries=0', '0'),
     ('-o=Acquire::Retries=5', '5'))
# Round 17 (#1516 audit): a zero first, then -o, -qo or -qqo with the
# setting attached, attached after `=`, separate, or separate with a leading
# `=`. apt drops the `=` only from an attached suffix, so the separate
# `=Acquire::Retries=5` names another key and the 0 stays.
OPTION_EQUALS_MATRIX = tuple(
    ('-o Acquire::Retries=0 ' + form % flag, '0' if form == '%s =Acquire::Retries=5' else '5')
    for flag in ('-o', '-qo', '-qqo')
    for form in ('%sAcquire::Retries=5', '%s=Acquire::Retries=5', '%s Acquire::Retries=5',
                 '%s =Acquire::Retries=5'))
OPTION_MATRIX += OPTION_EQUALS_MATRIX + (('-qo=Acquire::Retries=5', '5'), ('-qqoAcquire::Retries=5', '5'))
# Retries mentions this scan does not read: refused, whatever apt does.
OPTION_UNREAD = ('-o Acquire::Retries=5 -o =Acquire::Retries=0', '-o Acquire::Retries=5 -qo =Acquire::Retries=0',
                 '-o Acquire::Retries=5 --opt=Acquire::Retries=0', '-o Acquire::Retries=5 -c /dev/null',
                 '-o Acquire::Retries=5 --config-file=/dev/null', 'install retries-tool -o Acquire::Retries=5')


def _write_command(write):
    return lint.ci_text.shell_script(write).commands[0]


@unittest.skipIf(BASH is None, 'bash is not installed')
class BashOracleRules(unittest.TestCase):
    """Guarded config writes, each followed by a bare `apt-get update`, run
    by Bash with an apt-get stub that reads the config files (#1516 audit
    round 7): the lint must never pass a step whose apt-get ran without a
    retry configuration, and here it reads every form as Bash does."""

    def test_guarded_writes(self):
        wrong, compared = [], 0
        for write in WRITES:
            for name, form in guarded_forms(write).items():
                script = form + '\napt-get update'
                expected = bash_covered(script)
                if expected is None:
                    continue
                compared += 1
                actual = lint_covered(script)
                if actual != expected:
                    wrong.append((name, write, 'false pass' if actual else 'false finding'))
        self.assertGreaterEqual(compared, 40)
        self.assertEqual([item for item in wrong if item[2] == 'false pass'], [])
        # The false findings, all by the allowlist (#1516 round 9), which
        # credits only a literal write that is a simple top-level command
        # (or in the same `&&` chain as the apt use, or in the script's
        # last `&&` list): a write in a group or compound command, a
        # shell's -c script, after `&&` in a list that is not the last one
        # (a failing `&&` list there does not stop the script), or after a
        # `set` the prefix stops at. (A write after a substitution in its
        # list matches: echo then writes its own words, which apt rejects.)
        self.assertEqual({item[0] for item in wrong}, ALLOWLIST_FALSE_FINDINGS)

    def test_overwritten_redirect_writes_nothing(self):
        # The last stdout redirection wins: /etc/apt/apt.conf stays empty.
        for script in ("printf 'Acquire::Retries \"5\";\\n' > /etc/apt/apt.conf > /dev/null\napt-get update",
                       "printf 'Acquire::Retries \"5\";\\n' > /etc/apt/apt.conf >&2\napt-get update"):
            self.assertFalse(bash_covered(script), script)
            self.assertFalse(lint_covered(script), script)
        # Another descriptor's redirect leaves standard output in apt.conf,
        # but a write earns credit only with exactly one redirect (#1516
        # round 9): the lint fails closed.
        script = "printf 'Acquire::Retries \"5\";\\n' > /etc/apt/apt.conf 2> /dev/null\napt-get update"
        self.assertTrue(bash_covered(script))
        self.assertFalse(lint_covered(script))

    def test_audit_round_8_cases(self):
        for case in ("false && printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf || true; apt-get update",
                     "printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf > /dev/null; apt-get update",
                     "set -n; printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf; apt-get update",
                     "echo $(true) apt-get update"):
            self.assertEqual(len(findings({'Containerfile': BASE + 'RUN %s\n' % case})), 1, case)
            self.assertFalse(lint_covered(case), case)

    def test_audit_round_9_cases(self):
        # Final results (#1516 round 9): apt runs unconfigured or not at
        # all, so the step never counts as covered.
        write = "printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf"
        sequence = write + '; apt-get update'
        for case in ('false && { %s; }; true' % sequence, 'false && (%s); true' % sequence,
                     'exit 0; %s' % sequence, 'echo "$(false && %s)"' % write + '; apt-get update',
                     'echo "$(false && %s)"' % sequence,
                     "printf 'Acquire::Retries \"5\";' > /dev/null | tee /etc/apt/apt.conf; apt-get update",
                     write + '; > /etc/apt/apt.conf; apt-get update'):
            self.assertFalse(bash_covered(case), case)
            self.assertFalse(lint_covered(case), case)
            self.assertEqual(len(findings({'Containerfile': BASE + 'RUN %s\n' % case})), 1, case)
        # set -n that never runs or takes nothing: Bash configures apt.
        # Behind `||` or in a subshell the prefix stops (a false finding,
        # failing closed); `set --` sets arguments only and is credited.
        for case, credited in (('true || set -n; ' + sequence, False), ('(set -n); ' + sequence, False),
                               ('set -- -n; ' + sequence, True)):
            self.assertTrue(bash_covered(case), case)
            self.assertEqual(lint_covered(case), credited, case)

    def test_write_axis_emitted_bytes_and_credit(self):
        # Round 10: the lint's emitted bytes are exactly what Bash writes
        # (for every credited writer, echo, printf and tee alike, #1516
        # round 14), and only writes on the allowlist earn credit; none
        # falsely.
        for name, write in WRITE_AXIS.items():
            files = {}
            expected = bash_covered(write + '\napt-get update', files=files)
            command = _write_command(write)
            text = lint.emitted(command)
            to_file = '|' in write or command.redirections and command.redirections[0][0] == '1'
            if name in WRITE_AXIS_CREDITED:
                self.assertIsNotNone(text, name)
            if text is not None and to_file:
                self.assertEqual(files.get('apt.conf', b'').decode(), text, name)
            self.assertEqual(lint_covered(write + '\napt-get update'), name in WRITE_AXIS_CREDITED, name)
            self.assertEqual(image_covered(write, 'apt-get update'), name in WRITE_AXIS_CREDITED, name)
            if name in WRITE_AXIS_CREDITED:
                self.assertTrue(expected, name)

    def test_audit_round_10_writes(self):
        # Literal cases: each write emits no positive retry value.
        for write in ("printf -v cfg 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
                      "printf '%.0s' 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
                      "printf 'Acquire::Retries \"%s\";' 0 > /etc/apt/apt.conf"):
            self.assertFalse(bash_covered(write + '; apt-get update'), write)
            self.assertEqual(len(findings({'Containerfile': BASE + 'RUN %s; apt-get update\n' % write})), 1, write)
            self.assertEqual(len(findings({'Containerfile': BASE + 'RUN %s\n' % write + INSTALL})), 1, write)
        # A write in a step's name: runs nothing.
        step = workflow(JOB + "    - name: echo Acquire::Retries 5 > /etc/apt/apt.conf\n      run: echo hi\n"
                        + STEP_INSTALL)
        self.assertEqual(len(findings({'.github/workflows/ci.yml': step})), 1)
        # Write, overwrite, use: in three steps and in three RUN lines.
        write = "printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf"
        self.assertFalse(bash_covered(write, 'echo > /etc/apt/apt.conf', 'apt-get update'))
        self.assertFalse(lint_covered(write, 'echo > /etc/apt/apt.conf', 'apt-get update'))
        self.assertFalse(image_covered(write, 'echo > /etc/apt/apt.conf', 'apt-get update'))

    def test_state_axis_across_steps_and_run_lines(self):
        # Round 10: a write, then text that may disturb it, then apt: in one
        # script, in three steps and in three RUN lines. Any mention of the
        # path ends the credit (fail closed), so only the unrelated control
        # stays covered; the reference confirms each disturbance.
        write = WRITE_AXIS['printf']
        for name, middle in DISTURB_AXIS.items():
            expected = bash_covered(write, middle, 'apt-get update')
            self.assertEqual(expected, name in DISTURB_AXIS_INTACT, name)
            self.assertEqual(bash_covered('%s\n%s\napt-get update' % (write, middle)), expected, name)
            credited = name == 'unrelated'
            self.assertEqual(lint_covered('%s\n%s\napt-get update' % (write, middle)), credited, name)
            self.assertEqual(lint_covered(write, middle, 'apt-get update'), credited, name)
            self.assertEqual(image_covered(write, middle, 'apt-get update'), credited, name)

    def test_yaml_placement_axis(self):
        # Round 10: only a step's own `run:` value runs, and only in bash or
        # sh. The write in name:, env:, with: or under another shell earns
        # nothing; the reference runs only the `run:` value (echo hi).
        write = "printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf"
        quoted = "'%s'" % write.replace("'", "''")
        placements = {
            'name': '    - name: %s\n      run: echo hi\n' % quoted,
            'env': '    - env:\n        CFG: %s\n      run: echo hi\n' % quoted,
            'with': '    - uses: actions/checkout@v4\n      with:\n        run: %s\n' % quoted,
            'run': '    - run: %s\n' % quoted,
            'run-bash': '    - shell: bash\n      run: %s\n' % quoted,
            'run-bash-n': '    - shell: bash -n {0}\n      run: %s\n' % quoted,
            'run-python': '    - shell: python\n      run: %s\n' % quoted,
        }
        for name, step in placements.items():
            found = findings({'.github/workflows/ci.yml': workflow(JOB + step + STEP_INSTALL)})
            self.assertEqual(found == [], name in ('run', 'run-bash'), name)
        self.assertFalse(bash_covered('echo hi', 'apt-get update'))
        self.assertFalse(bash_covered('bash -n -c %s' % shlex.quote(write), 'apt-get update'))

    def test_load_order_axis(self):
        # Round 11: in one script, in two steps and in two RUN lines, then a
        # bare apt-get; credited exactly where the reference finds apt
        # configured by the files it loads last, and never falsely.
        for name, (first, second) in LOAD_ORDER_AXIS.items():
            expected = bash_covered(first, second, 'apt-get update')
            self.assertEqual(expected, name in LOAD_ORDER_CREDITED, name)
            self.assertEqual(bash_covered('%s\n%s\napt-get update' % (first, second)), expected, name)
            credited = name in LOAD_ORDER_CREDITED
            self.assertEqual(lint_covered('%s\n%s\napt-get update' % (first, second)), credited, name)
            self.assertEqual(lint_covered(first, second, 'apt-get update'), credited, name)
            self.assertEqual(image_covered(first, second, 'apt-get update'), credited, name)

    def test_audit_round_11_load_order(self):
        # The auditor's case: apt.conf "0", then 80retry "3": apt reads 0.
        script = (_set(0, MAIN), _set(3, PART + '80retry'), 'apt-get update')
        self.assertFalse(bash_covered(*script))
        self.assertFalse(lint_covered(*script))
        self.assertFalse(image_covered(*script))
        self.assertFalse(lint_covered('\n'.join(script)))

    def test_target_axis(self):
        for name, path in TARGET_AXIS.items():
            write = _set(5, path)
            expected = bash_covered(write, 'apt-get update')
            credited = name in TARGET_CREDITED
            if credited:
                self.assertTrue(expected, name)
            self.assertEqual(lint_covered(write + '\napt-get update'), credited, name)
            self.assertEqual(image_covered(write, 'apt-get update'), credited, name)
        self.assertFalse(bash_covered(_set(5, PART + '80retry.bak'), 'apt-get update'))

    def test_own_redirect_axis(self):
        # Round 11: the apt command's own redirections (and a group's, or a
        # pipeline beside it) run before apt reads its config.
        write = _set(5, PART + '80retries')
        for name, use in OWN_REDIRECT_AXIS.items():
            expected = bash_covered(write + '\n' + use)
            credited = name == 'unrelated-redirect'
            if credited:
                self.assertTrue(expected, name)
            if name in ('stdout-to-part', 'group-redirect'):
                self.assertFalse(expected, name)
            self.assertEqual(lint_covered(write + '\n' + use), credited, name)
            self.assertEqual(lint_covered(write, use), credited, name)
            self.assertEqual(image_covered(write, use), credited, name)

    def test_skippable_steps_and_shell_defaults_axis(self):
        # Round 11: a config step with `if:` or continue-on-error earns no
        # credit; nor does any step when a shell default of the job or the
        # workflow (block or flow) is not bash or sh.
        config = "      run: printf 'Acquire::Retries \"5\";' | sudo tee /etc/apt/apt.conf.d/80retries\n"
        for key in ('if: false', 'continue-on-error: true', "if: github.event_name == 'push'"):
            step = workflow(JOB + '    - %s\n%s' % (key, config) + STEP_INSTALL)
            self.assertEqual(len(findings({'.github/workflows/ci.yml': step})), 1, key)
        jobs_text = JOB + STEP_CONFIG + STEP_INSTALL
        for shell, covered in (('bash -n {0}', False), ('bash', True), ('sh', True), ('python', False)):
            job_block = jobs_text.replace('  steps:\n', '  defaults:\n    run:\n      shell: %s\n  steps:\n' % shell)
            job_flow = jobs_text.replace('  steps:\n', '  defaults: {run: {shell: "%s"}}\n  steps:\n' % shell)
            texts = {'job-block': workflow(job_block), 'job-flow': workflow(job_flow),
                     'workflow-block': workflow(jobs_text).replace(
                         'jobs:\n', 'defaults:\n  run:\n    shell: %s\njobs:\n' % shell),
                     'workflow-flow': workflow(jobs_text).replace(
                         'jobs:\n', 'defaults: {run: {shell: "%s"}}\njobs:\n' % shell)}
            for name, text in texts.items():
                self.assertEqual(findings({'.github/workflows/ci.yml': text}) == [], covered, (shell, name))

    def test_leading_redirects_and_dynamic_names(self):
        # Round 11: the prefix stops at a builtin behind a redirection or a
        # dynamic command name; the write after it may never run.
        write = _set(5, PART + '80retries')
        # Round 12: joined and spaced redirections, paired.
        for prefix in ('>/dev/null exit 0', '2>&1 exit 0', 'e=exit; $e 0', 'e=exit; ${e} 0',
                       'exit>/dev/null', 'exit >/dev/null', 'exit</dev/null', 'exit </dev/null',
                       'exit&>/dev/null', 'exit &>/dev/null', 'exit>>/dev/null', 'exit<<<x'):
            script = '%s; %s' % (prefix, write)
            self.assertFalse(bash_covered(script, 'apt-get update'), prefix)
            self.assertFalse(lint_covered(script, 'apt-get update'), prefix)
            self.assertFalse(image_covered(script, 'apt-get update'), prefix)
        # Positive controls: a redirection on a safe command, joined or not.
        for prefix in ('>/dev/null true', 'true>/dev/null', 'true >/dev/null', 'true&>/dev/null'):
            script = '%s; %s' % (prefix, write)
            self.assertTrue(bash_covered(script, 'apt-get update'), prefix)
            self.assertTrue(lint_covered(script, 'apt-get update'), prefix)
            self.assertTrue(image_covered(script, 'apt-get update'), prefix)

    def test_value_axis(self):
        # Round 15: the reference stub reads each value as apt does; the
        # lint credits only plain decimals in range, in a written file and
        # as an -o option, and never one the reference finds unconfigured.
        for value in VALUE_AXIS:
            write = "echo 'Acquire::Retries \"%s\";' >/etc/apt/apt.conf" % value
            expected = bash_covered(write, 'apt-get update')
            credited = value in VALUE_CREDITED
            if credited:
                self.assertTrue(expected, repr(value))
            self.assertEqual(lint_covered(write, 'apt-get update'), credited, repr(value))
            self.assertEqual(image_covered(write, 'apt-get update'), credited, repr(value))
            option = "apt-get -o 'Acquire::Retries=%s' update" % value
            self.assertEqual(lint_covered(option), credited, repr(value))
            self.assertEqual(image_covered(option), credited, repr(value))

    def test_option_matrix(self):
        # Round 16: the last setting wins, in every spelling apt reads; the
        # lint credits exactly the positive plain values, in a workflow and
        # an image, and the reference agrees.
        for sequence, value in OPTION_MATRIX:
            use = 'apt-get %s update' % sequence
            credited = value in ('5', '2147483647')
            self.assertEqual(lint_covered(use), credited, sequence)
            self.assertEqual(image_covered(use), credited, sequence)
            self.assertEqual(bash_covered(use), credited, sequence)
        for sequence in OPTION_UNREAD:
            use = 'apt-get %s update' % sequence
            self.assertFalse(lint_covered(use), sequence)
            self.assertFalse(image_covered(use), sequence)

    def test_audit_round_16_cases(self):
        for sequence in ('-o Acquire::Retries=5 --Option=Acquire::Retries=0',
                         '-o Acquire::Retries=5 --Option=Acquire::Retries=4294967296',
                         '-o Acquire::Retries=5 --OPTION Acquire::Retries=0',
                         '-o Acquire::Retries=5 -o=Acquire::Retries=0'):
            use = 'apt-get %s update' % sequence
            self.assertFalse(bash_covered(use), sequence)
            self.assertFalse(lint_covered(use), sequence)
            self.assertFalse(image_covered(use), sequence)
        # APT_CONFIG names another config file: no file credit after it.
        write = _set(5, PART + '80retries')
        self.assertFalse(lint_covered(write, 'export APT_CONFIG=/tmp/zero; apt-get update'))
        self.assertFalse(image_covered(write, 'APT_CONFIG=/tmp/zero apt-get update'))

    def test_audit_round_17_cases(self):
        # A separate word keeps its leading `=`: not the retries key, so the
        # zero before it stands. Attached, the `=` is dropped and 5 wins.
        for flag in ('-o', '-qo', '-qqo'):
            use = 'apt-get -o Acquire::Retries=0 %s =Acquire::Retries=5 update' % flag
            self.assertFalse(bash_covered(use), flag)
            self.assertFalse(lint_covered(use), flag)
            self.assertFalse(image_covered(use), flag)
            use = 'apt-get -o Acquire::Retries=0 %s=Acquire::Retries=5 update' % flag
            self.assertTrue(bash_covered(use), flag)
            self.assertTrue(lint_covered(use), flag)
            self.assertTrue(image_covered(use), flag)

    @unittest.skipIf(APT_CONFIG is None, 'apt-config is not installed')
    def test_option_matrix_against_real_apt_config(self):
        # Real option sequences, read by apt-config itself: the reference
        # stub agrees, and the lint credits none that apt reads as no
        # retries.
        for sequence, _ in OPTION_MATRIX + tuple((sequence, None) for sequence in OPTION_UNREAD):
            done = subprocess.run([APT_CONFIG] + sequence.split() + ['shell', 'N', 'Acquire::Retries/i'],
                                  capture_output=True, text=True, env={'LC_ALL': 'C', 'PATH': '/usr/bin:/bin'},
                                  timeout=20)
            read = re.fullmatch(r"N='(-?\d+)'\s*", done.stdout) if done.returncode == 0 else None
            apt_positive = bool(read) and int(read[1]) > 0
            use = 'apt-get %s update' % sequence
            if 'retries-tool' not in sequence and '--opt=' not in sequence:
                self.assertEqual(bool(bash_covered(use)), apt_positive, sequence)
            if lint_covered(use):
                self.assertTrue(apt_positive, sequence)

    def test_audit_round_15_cases(self):
        # 4294967296 wraps to 0 in apt's C int; a no-break space before 5 is
        # not C whitespace. Both leave apt unconfigured, at the workflow,
        # image and option levels; 5 and ' 5' are the reference controls.
        for value in ('4294967296', '\u00a05'):
            write = "echo 'Acquire::Retries \"%s\";' >/etc/apt/apt.conf" % value
            self.assertFalse(bash_covered(write, 'apt-get update'), repr(value))
            self.assertFalse(lint_covered(write, 'apt-get update'), repr(value))
            self.assertFalse(image_covered(write, 'apt-get update'), repr(value))
            self.assertFalse(lint_covered("apt-get -o 'Acquire::Retries=%s' update" % value), repr(value))
            self.assertFalse(image_covered("apt-get -o 'Acquire::Retries=%s' update" % value), repr(value))
        for value in ('5', ' 5'):
            self.assertTrue(bash_covered("echo 'Acquire::Retries \"%s\";' >/etc/apt/apt.conf" % value,
                                         'apt-get update'), repr(value))

    @unittest.skipIf(APT_CONFIG is None, 'apt-config is not installed')
    def test_value_axis_against_real_apt_config(self):
        # An independent reference where apt is installed (the Ubuntu CI
        # runner): apt-config reads each file as apt does. The stub agrees
        # with it, and the lint credits no value apt reads as no retries.
        for value in VALUE_AXIS:
            with tempfile.TemporaryDirectory() as directory:
                path = Path(directory, 'retries.conf')
                path.write_text('Acquire::Retries "%s";\n' % value, encoding='utf-8')
                done = subprocess.run([APT_CONFIG, '-c', str(path), 'shell', 'N', 'Acquire::Retries/i'],
                                      capture_output=True, text=True, env={'LC_ALL': 'C', 'PATH': '/usr/bin:/bin'},
                                      timeout=20)
                read = re.fullmatch(r"N='(-?\d+)'\s*", done.stdout) if done.returncode == 0 else None
                apt_positive = bool(read) and int(read[1]) > 0
            write = "echo 'Acquire::Retries \"%s\";' >/etc/apt/apt.conf" % value
            self.assertEqual(bool(bash_covered(write, 'apt-get update')), apt_positive, repr(value))
            if value in VALUE_CREDITED:
                self.assertTrue(apt_positive, repr(value))

    def test_audit_round_14_cases(self):
        # An escaped or empty-quoted 1 before `>` is an argument: echo then
        # writes `Acquire::Retries 1 "5";`, which apt rejects. Bare `1>` is
        # standard output; a quoted "1" is an argument too.
        for write, credited in (("echo Acquire::Retries \\1>/etc/apt/apt.conf '\"5\";'", False),
                                ("echo Acquire::Retries ''1>/etc/apt/apt.conf '\"5\";'", False),
                                ("echo Acquire::Retries '\"5\";' 1>/etc/apt/apt.conf", True),
                                ("echo Acquire::Retries \"1\">/etc/apt/apt.conf '\"5\";'", False)):
            self.assertEqual(bash_covered(write, 'apt-get update'), credited, write)
            self.assertEqual(lint_covered(write, 'apt-get update'), credited, write)
            self.assertEqual(image_covered(write, 'apt-get update'), credited, write)

    def test_audit_round_13_cases(self):
        # Chained adjacent redirections and a variable descriptor before a
        # builtin, then a credited write; apt in another step and RUN line.
        write = _set(3, PART + '80retry')
        for prefix in ('2>&1>/dev/null exit', '{fd}>/dev/null exit', '2>&1>x exit', '{fd}>x exit',
                       '>/dev/null 2>&1 exit', '2>&1 >/dev/null exit'):
            script = '%s; %s' % (prefix, write)
            self.assertFalse(bash_covered(script, 'apt-get update'), prefix)
            self.assertFalse(lint_covered(script, 'apt-get update'), prefix)
            self.assertFalse(image_covered(script, 'apt-get update'), prefix)
        for prefix in ('2>&1>/dev/null true', '{fd}>/dev/null true', '>/dev/null 2>&1 true'):
            script = '%s; %s' % (prefix, write)
            self.assertTrue(bash_covered(script, 'apt-get update'), prefix)
            self.assertTrue(lint_covered(script, 'apt-get update'), prefix)
            self.assertTrue(image_covered(script, 'apt-get update'), prefix)

    def test_redirection_lexing_is_linear(self):
        # Round 13: one pass over the characters. A long run of adjacent
        # redirections scans in linear time (the round-12 splitter was
        # quadratic: 1.57 s at 2000); the best of three runs each, so a busy
        # runner does not decide the ratio.
        def best(count):
            text = 'true' + '>/dev/null' * count
            times = []
            for _ in range(3):
                lint.ci_text.shell_script.cache_clear()
                started = time.perf_counter()
                lint.ci_text.shell_script(text)
                times.append(time.perf_counter() - started)
            return min(times)
        small, large = best(2000), best(8000)
        self.assertLess(small, 0.5)
        self.assertLess(large / small, 8)  # linear is about 4, quadratic 16

    def test_audit_round_12_cases(self):
        # A builtin behind a joined redirection, before each credited write
        # of the write axis, then apt in a separate step and RUN line.
        for prefix in ('exit>/dev/null', 'exit</dev/null', 'exit&>/dev/null'):
            for name in sorted(WRITE_AXIS_CREDITED):
                script = '%s; %s' % (prefix, WRITE_AXIS[name])
                self.assertFalse(bash_covered(script, 'apt-get update'), (prefix, name))
                self.assertFalse(lint_covered(script, 'apt-get update'), (prefix, name))
                self.assertFalse(image_covered(script, 'apt-get update'), (prefix, name))
        # Leading-dot parts files are skipped by apt.
        for name in ('.hidden.conf', '.conf'):
            write = _set(5, PART + name)
            self.assertFalse(bash_covered(write, 'apt-get update'), name)
            self.assertFalse(lint_covered(write, 'apt-get update'), name)
            self.assertFalse(image_covered(write, 'apt-get update'), name)

    def test_known_gap_removal_without_naming_the_path(self):
        # KNOWN GAP (#1516 round 11, accepted as a follow-up): a removal
        # that never names apt.conf or /etc/apt (a glob or a cd-relative
        # path) does not end the credit, so this stage passes although apt
        # runs unconfigured. This asserts the current, wrong result; it is
        # never run by the reference (it would touch the host's /etc).
        self.assertTrue(image_covered(_set(5, PART + '80retries'), 'cd /etc && rm -rf apt', 'apt-get update'))

    def test_positive_controls_run_the_write(self):
        for write in WRITES:
            self.assertTrue(bash_covered(write + '\napt-get update'), write)
            self.assertTrue(lint_covered(write + '\napt-get update'), write)

    def test_audit_round_7_cases(self):
        # Each case followed by a bare apt-get: the write never happens.
        for case in ("true || printf 'Acquire::Retries \"5\";' > /etc/apt/apt.conf",
                     "bash -nc 'echo Acquire::Retries 5 > /etc/apt/apt.conf'",
                     "echo 'echo Acquire::Retries 5 > /etc/apt/apt.conf'"):
            script = case + '\napt-get update'
            self.assertFalse(bash_covered(script), case)
            self.assertFalse(lint_covered(script), case)
            image = BASE + 'RUN %s\nRUN apt-get update\n' % case
            self.assertEqual(len(findings({'Containerfile': image})), 1, case)


class Main(unittest.TestCase):
    def test_exit_status_lists_every_finding(self):
        with Repository({'a/Containerfile': BASE + INSTALL,
                         '.github/workflows/w.yml': workflow(JOB + STEP_INSTALL)}) as root:
            with mock.patch('sys.stdout', new_callable=io.StringIO) as out, \
                    mock.patch('sys.stderr', new_callable=io.StringIO):
                self.assertEqual(lint.main(['--root', str(root)]), 1)
            self.assertEqual(len(out.getvalue().splitlines()), 2)

    def test_exit_zero_when_clean(self):
        with Repository({'Containerfile': BASE + CONFIG + INSTALL}) as root:
            with mock.patch('sys.stdout', new_callable=io.StringIO):
                self.assertEqual(lint.main(['--root', str(root)]), 0)

    def test_node_modules_and_vendor_are_skipped(self):
        files = {'node_modules/x/Dockerfile': BASE + INSTALL,
                 'vendor/y/Containerfile': BASE + INSTALL}
        self.assertEqual(findings(files), [])


if __name__ == '__main__':
    unittest.main()
