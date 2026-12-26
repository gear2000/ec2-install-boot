//go:build !stage1

package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// command is one command: its line in the usage, and what it runs. The table below drives the
// dispatch, --help and the usage in the README, so that they cannot differ.
type command struct {
	name  string
	args  string // as the usage shows them. "..." takes more than one
	about string
	flags string // those of the flags in dispatch that it takes
	run   func(context.Context, *call) error
	// onInstance is set for the commands of the boot script, which take the bucket from the instance tags.
	onInstance func(args []string, out io.Writer) error
}

const keyArgs = "[--stage0-scripts LIST] [--stage2-scripts LIST] [--stage1-image IMAGE] [--stage2-image IMAGE] [--transition switchroot|kexec]"

var commands []command

func init() {
	run = dispatch
	commands = []command{
		{"check", "[--json]", "Read the whole bucket, EC2 and the registries, and print each mistake and what to do.\nExit 1 when there is an error.", "json", check, nil},
		{"definition list", "[--json]", "", "json", definitionList, nil},
		{"definition show", "NAME [--json]", "Each key an instance with this definition gets, and the file it comes from.", "json", definitionShow, nil},
		{"definition create", "NAME " + keyArgs, "", "keys", definitionCreate, nil},
		{"definition set", "NAME " + keyArgs, "Change the keys given and keep the others. An empty value removes a key: --transition=", "keys", definitionSet, nil},
		{"definition delete", "NAME", "Refused while an instance uses it.", "", definitionDelete, nil},
		{"script list", "[--json]", "", "json", scriptList, nil},
		{"script show", "NAME", "The script itself, on stdout.", "", scriptShow, nil},
		{"script set", "NAME FILE [--yes]", "Upload FILE as scripts/NAME, for STAGE0_SCRIPTS and STAGE2_SCRIPTS. --yes replaces a script with other content.\nStage 0 runs it from its next boot on. Stage 2 gets it at the next install of a machine.", "yes", scriptSet, nil},
		{"script delete", "NAME", "Refused while a definition or an instance names it.", "", scriptDelete, nil},
		{"instance list", "[--definition NAME] [--ids] [--json]", "The instances of this bucket, where each one is, and what is wrong with it.\n--definition: only those that use NAME. --ids: only the IDs of those that run.", "json definition-filter ids", instanceList, nil},
		{"instance show", "ID [--json]", "What is set, where each key comes from, where the instance is and what its next boot does.", "json", instanceShow, nil},
		{"instance set", "ID... [--definition NAME] " + keyArgs, "Change the keys given for these instances only. An empty value removes a key.", "keys definition", instanceSet, nil},
		{"instance install", "ID... [--reboot] [--yes]", "The next boot wipes disk 1 and installs stage 1 and stage 2.", "reboot yes", riskier("install", true), nil},
		{"instance clear-install", "ID... [--reboot] [--yes]", "", "reboot yes", safer("install", false), nil},
		{"instance hold", "ID... [--reboot] [--yes]", "The next boot stays in stage 0, with SSM, and touches no disk.", "reboot yes", safer("hold", true), nil},
		{"instance clear-hold", "ID... [--reboot] [--yes]", "", "reboot yes", riskier("hold", false), nil},
		{"instance local", "ID... [--reboot] [--yes]", "The next boots boot stage 2, also with install there.", "reboot yes", safer("local", true), nil},
		{"instance clear-local", "ID... [--reboot] [--yes]", "", "reboot yes", riskier("local", false), nil},
		{"instance reboot", "ID... [--yes]", "", "yes", riskier("", false), nil},
		{"instance forget", "ID...", "Delete the folder of an instance that is gone. It does not terminate anything.", "", instanceForget, nil},
		{"version", "", "The commit this program was built from.", "", nil,
			func(_ []string, out io.Writer) error { _, err := fmt.Fprintln(out, version); return err }},

		{"self show", "", "What S3 says about this instance, for the boot scripts.", "", nil,
			func(_ []string, out io.Writer) error {
				return onInstance(func(ctx context.Context) error { return selfShow(ctx, out) })
			}},
		{"self get", "KEY", "Write an object of the bucket to stdout.", "", nil,
			func(args []string, out io.Writer) error {
				return onInstance(func(ctx context.Context) error { return selfGet(ctx, args[0], out) })
			}},
		{"self delete", "KEY", "Delete an object of the bucket.", "", nil,
			func(args []string, _ io.Writer) error {
				return onInstance(func(ctx context.Context) error { return selfDelete(ctx, args[0]) })
			}},
		{"self report", "runs|stays|left", "Write instances/<id>/report, with the last lines of the boot service.", "", nil,
			func(args []string, _ io.Writer) error {
				return onInstance(func(ctx context.Context) error { return selfReport(ctx, args[0]) })
			}},
		{"lookup", "IMAGE...", "Fail when a registry does not have one of the images.", "", nil,
			func(args []string, _ io.Writer) error {
				return onInstance(func(ctx context.Context) error {
					for _, image := range args {
						if err := lookup(ctx, image); err != nil {
							return err
						}
					}
					return nil
				})
			}},
		// export has its own limit, on the time without data.
		{"export", "IMAGE", "Write the files of an OCI image to stdout, as tar.", "", nil,
			func(args []string, out io.Writer) error { return retryable(export(context.Background(), args[0], out)) }},
	}
}

func selfGet(ctx context.Context, key string, out io.Writer) error {
	t, err := openThisInstance(ctx)
	if err != nil {
		return err
	}
	data, found, err := t.bucket.get(ctx, key)
	if err == nil && !found {
		err = fmt.Errorf("%s does not exist", key)
	}
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

func selfDelete(ctx context.Context, key string) error {
	t, err := openThisInstance(ctx)
	if err != nil {
		return err
	}
	return t.bucket.delete(ctx, key)
}

// wants is the number of arguments that the command needs: the words before the first flag.
func (c command) wants() int {
	required, _, _ := strings.Cut(c.args, "[")
	return len(strings.Fields(required))
}

// usage is the lines of a command in the help.
func (c command) usage() string {
	s := "  " + strings.TrimSpace(c.name+" "+c.args) + "\n"
	if c.about != "" {
		s += "      " + strings.ReplaceAll(c.about, "\n", "\n      ") + "\n"
	}
	return s
}

// usagePage is the whole help. The README has the same text, and a test compares the two.
func usagePage() string {
	var operator, self string
	for _, c := range commands {
		if c.run != nil || c.name == "version" {
			operator += c.usage()
		} else {
			self += c.usage()
		}
	}
	return `usage: ec2-install-boot COMMAND [--bucket BUCKET]

The bucket can also come from EC2_INSTALL_BOOT_BUCKET, the region and the credentials from the usual AWS
settings, such as AWS_REGION and AWS_PROFILE. COMMAND --help prints the lines of one command.
--reboot reboots each instance with EC2 after its file is written.
--yes goes on after a warning. Without it, a command that needs it prints the warning and stops.
LIST names scripts, with commas and no spaces: 10-disk.sh,50-install.sh. They run sorted by name.

` + operator + `
On the instance, with the bucket from its tags:

` + self
}

// call is one run of a command of the operator.
type call struct {
	*account
	out               io.Writer
	typed             string // the command line, to repeat it with --yes
	args              []string
	listen            string
	json, yes, reboot bool
	ids               bool
	definition        string            // only the instances that use it
	given             map[string]string // the keys to set
}

var (
	validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	validID   = regexp.MustCompile(`^i-[0-9a-f]+$`)
)

func flagOf(key string) string { return strings.ToLower(strings.ReplaceAll(key, "_", "-")) }

// dispatch finds the command in the table, reads its flags and runs it.
func dispatch(args []string, out io.Writer) error {
	var c command
	for _, candidate := range commands {
		if words := strings.Fields(candidate.name); len(args) >= len(words) && slices.Equal(words, args[:len(words)]) {
			c = candidate
		}
	}
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		text := usagePage()
		if c.name != "" {
			text = "usage: ec2-install-boot COMMAND [--bucket BUCKET]\n\n" + c.usage()
		}
		_, err := io.WriteString(out, text)
		return err
	}
	if len(args) == 0 {
		return errors.New(usagePage())
	}
	if c.name == "" {
		return fmt.Errorf("unknown command %q. ec2-install-boot --help lists them", strings.Join(args[:min(2, len(args))], " "))
	}

	o := &call{out: out, typed: "ec2-install-boot " + strings.Join(args, " "), given: map[string]string{}}
	flags := flag.NewFlagSet(c.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	bucketName := os.Getenv("EC2_INSTALL_BOOT_BUCKET")
	if c.run != nil {
		flags.StringVar(&bucketName, "bucket", bucketName, "")
	}
	if c.name == "ui" {
		o.listen = "127.0.0.1:8484"
		flags.StringVar(&o.listen, "listen", o.listen, "")
	}
	for _, f := range strings.Fields(c.flags) {
		switch f {
		case "json":
			flags.BoolVar(&o.json, "json", false, "")
		case "yes":
			flags.BoolVar(&o.yes, "yes", false, "")
		case "reboot":
			flags.BoolVar(&o.reboot, "reboot", false, "")
		case "ids":
			flags.BoolVar(&o.ids, "ids", false, "")
		case "definition-filter":
			flags.StringVar(&o.definition, "definition", "", "")
		case "definition":
			flags.Func("definition", "", func(v string) error { o.given["DEFINITION"] = v; return nil })
		case "keys":
			for _, key := range keys[1:] {
				flags.Func(flagOf(key), "", func(v string) error { o.given[key] = v; return nil })
			}
		}
	}
	// The flag package stops at the first argument that is not a flag. Go on after it.
	for rest := args[len(strings.Fields(c.name)):]; ; rest = flags.Args()[1:] {
		if err := flags.Parse(rest); err != nil {
			return fmt.Errorf("%w. The usage:\n%s", err, c.usage())
		}
		if flags.NArg() == 0 {
			break
		}
		if arg := flags.Arg(0); !validID.MatchString(arg) || !slices.Contains(o.args, arg) { // an ID given twice is one instance
			o.args = append(o.args, arg)
		}
	}
	if want := c.wants(); len(o.args) < want || len(o.args) > want && !strings.Contains(c.args, "...") {
		return fmt.Errorf("%s: wrong number of arguments. The usage:\n%s", c.name, c.usage())
	}
	if c.run == nil {
		return c.onInstance(o.args, out)
	}
	if bucketName == "" {
		return errors.New("no bucket: use --bucket or EC2_INSTALL_BOOT_BUCKET")
	}
	for i, arg := range o.args {
		noun, valid := strings.Fields(c.name)[0], validName
		if noun == "instance" {
			valid = validID
		}
		if (i == 0 || noun == "instance") && !valid.MatchString(arg) {
			return fmt.Errorf("%q is not a valid %s name", arg, noun)
		}
	}
	if strings.Contains(c.flags, "keys") && len(o.given) == 0 {
		return fmt.Errorf("%s needs a key to set. The usage:\n%s", c.name, c.usage())
	}
	ctx := context.Background()
	var err error
	if o.account, err = openAccount(ctx, bucketName); err != nil {
		return err
	}
	if err := c.run(ctx, o); err != nil {
		if a := advice(err); a != "" {
			return fmt.Errorf("%w\n%s", err, a)
		}
		return err
	}
	return nil
}

// refusal is a command that stopped before it wrote what it was asked to. yes says that --yes goes on
// in spite of it. A failure of AWS or a bad value is no refusal.
type refusal struct {
	msg string
	yes bool
}

func (r refusal) Error() string { return r.msg }

// field is one named value of the output. The value nil means that it could not be read: the text says
// so, and the JSON has null.
type field struct {
	name  string
	value any // string, bool, time.Time, []string, or map[string]time.Time
}

type record []field

func (r record) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	for i, f := range r {
		if t, ok := f.value.(time.Time); ok && t.IsZero() {
			f.value = "" // there is no such time
		}
		value, err := json.Marshal(f.value)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "%c%q:%s", "{,"[min(i, 1)], f.name, value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// age is a duration as people say it: 40s, 12m, 3h, 5d.
func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.IsZero():
		return ""
	case d < 0:
		return "0s"
	case d < 2*time.Minute:
		return fmt.Sprintf("%ds", d/time.Second)
	case d < 2*time.Hour:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%dd", d/(24*time.Hour))
}

func text(value any) string {
	switch v := value.(type) {
	case nil:
		return "not read"
	case bool:
		return map[bool]string{true: "yes", false: "no"}[v]
	case time.Time:
		return age(v)
	case []string:
		return strings.Join(v, "; ")
	case map[string]time.Time:
		var all []string
		for _, name := range slices.Sorted(maps.Keys(v)) {
			all = append(all, name+" "+age(v[name]))
		}
		return strings.Join(all, ", ")
	}
	return fmt.Sprint(value)
}

func (c *call) printJSON(v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.out, "%s\n", data)
	return err
}

// print prints one thing: KEY=value lines, or a JSON object with the same names.
func (c *call) print(r record) error {
	if c.json {
		return c.printJSON(r)
	}
	for _, f := range r {
		value := text(f.value)
		switch v := f.value.(type) {
		case time.Time:
			if !v.IsZero() {
				value = fmt.Sprintf("%s (%s ago)", v.UTC().Format(time.RFC3339), age(v))
			}
		case []string: // lines of a log
			value = ""
			for _, line := range v {
				value += "\n  " + line
			}
		}
		if _, err := fmt.Fprintf(c.out, "%s=%s\n", f.name, value); err != nil {
			return err
		}
	}
	return nil
}

// printTable prints a list: columns, or a JSON array of objects with the same names.
func (c *call) printTable(records []record) error {
	if c.json {
		return c.printJSON(append([]record{}, records...)) // an empty list is [], not null
	}
	if len(records) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	row := func(r record, cell func(field) string) {
		var cells []string
		for _, f := range r {
			cells = append(cells, cell(f))
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	row(records[0], func(f field) string { return f.name })
	for _, r := range records {
		row(r, func(f field) string { return cmp.Or(text(f.value), "-") })
	}
	return w.Flush()
}

func (c *call) say(format string, args ...any) { fmt.Fprintf(c.out, format+"\n", args...) }
