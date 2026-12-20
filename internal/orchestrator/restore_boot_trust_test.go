package orchestrator

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// The audit's hostile lines, inverted: none of them is carried, all are listed.
func TestMergeKernelCmdlineCarriesOnlyKnownParameters(t *testing.T) {
	cases := []struct {
		name     string
		source   string
		wantNot  []string
		wantAdd  []string
		wantKept []string
	}{
		{name: "init", source: "quiet init=/bin/sh", wantNot: []string{"init=/bin/sh"}, wantAdd: []string{"quiet"}},
		{name: "systemd.run", source: "systemd.run=/bin/id", wantNot: []string{"systemd.run=/bin/id"}},
		{name: "sysctl.kernel", source: "sysctl.kernel.modprobe=/tmp/x", wantNot: []string{"sysctl.kernel.modprobe=/tmp/x"}},
		{name: "lsm", source: "lsm=none apparmor=0", wantNot: []string{"lsm=none", "apparmor=0"}},
		{name: "rdinit, break, single", source: "rdinit=/x break=top single", wantNot: []string{"rdinit=/x", "break=top", "single"}},
		{name: "quoted multi-word token", source: `quiet "x root=/dev/sda y"`, wantNot: []string{`"x root=/dev/sda y"`}, wantAdd: []string{"quiet"}},
		{name: "line feed inside a token", source: "quiet \"a\nb\"", wantNot: []string{"\"a\nb\""}, wantAdd: []string{"quiet"}},
		{name: "shell characters", source: "quiet a=$x b=`id` c=\\d", wantNot: []string{"a=$x", "b=`id`", `c=\d`}, wantAdd: []string{"quiet"}},
		{name: "shell characters on a known key", source: "console=$x quiet=`id` video=a\\b isolcpus=\"1", wantNot: []string{"console=$x", "quiet=`id`", `video=a\b`, `isolcpus="1`}},
		{name: "control and non-ASCII", source: "console=tty\x1b0 console=ttyé", wantNot: []string{"console=tty\x1b0", "console=ttyé"}},
		{name: "initcall_blacklist other value", source: "initcall_blacklist=sysfb_init initcall_blacklist=foo initcall_blacklist=sysfb_init,x", wantNot: []string{"initcall_blacklist=foo", "initcall_blacklist=sysfb_init,x"}, wantAdd: []string{"initcall_blacklist=sysfb_init"}},
		{name: "duplicates listed once", source: "init=/x init=/x", wantNot: []string{"init=/x"}},
		{name: "system parameters are not listed", source: "root=/dev/sda1 ro BOOT_IMAGE=/x init=/x", wantNot: []string{"init=/x"}},
		{name: "after -- is ignored", source: "quiet -- init=/x", wantAdd: []string{"quiet"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeKernelCmdline(tc.source, "")
			if !reflect.DeepEqual(got.notKnown, tc.wantNot) {
				t.Errorf("notKnown = %q, want %q", got.notKnown, tc.wantNot)
			}
			if !reflect.DeepEqual(got.added, tc.wantAdd) {
				t.Errorf("added = %q, want %q", got.added, tc.wantAdd)
			}
		})
	}
}

func TestMergeKernelCmdlineCarriesTheApprovedList(t *testing.T) {
	known := []string{
		"intel_iommu=on", "amd_iommu=on", "iommu=pt", "iommu.passthrough=1", "iommu.strict=0", "intremap=no_x2apic_optout",
		"vfio-pci.ids=10de:1b80,10de:10f0", "vfio_iommu_type1.allow_unsafe_interrupts=1", "vfio", "pcie_acs_override=downstream,multifunction",
		"initcall_blacklist=sysfb_init",
		"kvm.ignore_msrs=1", "kvm-intel.nested=1", "kvm_amd.nested=1",
		"pci=realloc", "pcie_aspm=off", "pcie_port_pm=off", "nvme_core.default_ps_max_latency_us=0", "usbcore.autosuspend=-1",
		"video=efifb:off", "nomodeset", "i915.enable_gvt=1", "amdgpu.dc=0", "nouveau.modeset=0", "console=ttyS0,115200", "consoleblank=0", "quiet",
		"processor.max_cstate=1", "intel_idle.max_cstate=0", "intel_pstate=disable", "amd_pstate=passive", "isolcpus=2-3", "nohz_full=2-3", "rcu_nocbs=2-3",
		"net.ifnames=0", "biosdevname=0",
	}
	got := mergeKernelCmdline(strings.Join(known, " "), "")
	if !reflect.DeepEqual(got.added, known) {
		t.Fatalf("added = %q\nwant    %q", got.added, known)
	}
	if len(got.notKnown) != 0 {
		t.Fatalf("notKnown = %q", got.notKnown)
	}
	// Not on the list, whatever they look like.
	for _, tok := range []string{"intel_iommux=on", "kvmx.a=1", "iommux.a=1", "pcie=on", "quietly", "net.ifnames.x=1", "mem_encrypt=on", "transparent_hugepage=madvise"} {
		if m := mergeKernelCmdline(tok, ""); len(m.added) != 0 || len(m.notKnown) != 1 {
			t.Errorf("%q: added=%q notKnown=%q", tok, m.added, m.notKnown)
		}
	}
}

func TestMergeKernelCmdlineOrdinaryLineIsUnchanged(t *testing.T) {
	got := mergeKernelCmdline("BOOT_IMAGE=/vmlinuz root=/dev/sda ro quiet intel_iommu=on iommu=pt vfio-pci.ids=10de:1b80", "quiet")
	if got.merged != "quiet intel_iommu=on iommu=pt vfio-pci.ids=10de:1b80" || len(got.notKnown) != 0 {
		t.Fatalf("merge = %+v", got)
	}
}

func bootLog(t *testing.T, files map[string]string, outputs map[string]string, target bootTarget, source string) (string, bool, bool) {
	t.Helper()
	bootFixture(t, files, outputs, nil)
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&buf)
	changed, warned := mergeBootKernelCmdline(logger, "/", target, source)
	return buf.String(), changed, warned
}

func TestBootMergeListsNotKnownParametersBeforeTheAddedLine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		files  map[string]string
		target bootTarget
		file   string
	}{
		{"GRUB", map[string]string{"/etc/default/grub": stockGrubDefault}, bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, "/etc/default/grub"},
		{"systemd-boot", map[string]string{"/etc/kernel/cmdline": "root=ZFS=rpool/ROOT/pve-1 boot=zfs quiet\n"}, bootTarget{kind: bootLoaderSystemdBoot, file: "/etc/kernel/cmdline", proxmoxBootTool: true}, "/etc/kernel/cmdline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.target.file = tc.file
			log, changed, _ := bootLog(t, tc.files, nil, tc.target, "init=/bin/sh intel_iommu=on systemd.run=/bin/id")
			if !changed {
				t.Fatalf("intel_iommu=on must be written:\n%s", log)
			}
			notKnown := "Boot configuration - backup parameters not carried, not known to ProxSave: init=/bin/sh systemd.run=/bin/id"
			added := "Boot configuration - kernel parameters added to " + tc.file + ": intel_iommu=on"
			if strings.Count(log, notKnown) != 1 {
				t.Fatalf("missing or repeated line %q:\n%s", notKnown, log)
			}
			if strings.Index(log, notKnown) > strings.Index(log, added) || !strings.Contains(log, added) {
				t.Fatalf("not-known line must come before the added line:\n%s", log)
			}
			if !strings.Contains(log, "] INFO") && !strings.Contains(log, "INFO") {
				t.Fatalf("no INFO in log:\n%s", log)
			}
			data, _ := restoreFS.ReadFile(tc.file)
			if strings.Contains(string(data), "init=") || strings.Contains(string(data), "systemd.run") {
				t.Fatalf("hostile parameter written:\n%s", data)
			}
		})
	}
}

func TestBootMergeNothingToAddLeavesTheTargetAndStillListsNotKnown(t *testing.T) {
	log, changed, warned := bootLog(t, map[string]string{"/etc/default/grub": stockGrubDefault}, nil,
		bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, "init=/bin/sh quiet")
	if changed || warned {
		t.Fatalf("changed=%v warned=%v", changed, warned)
	}
	if !strings.Contains(log, "not known to ProxSave: init=/bin/sh") || !strings.Contains(log, "no kernel parameters to add to /etc/default/grub") {
		t.Fatalf("log:\n%s", log)
	}
	data, _ := restoreFS.ReadFile("/etc/default/grub")
	if string(data) != stockGrubDefault {
		t.Fatalf("target changed:\n%s", data)
	}
}

// Where nothing is written the line that printed the carried parameters keeps its
// form, and the not-known ones are printed on the INFO line too.
func TestBootMergeNotWrittenPathsListNotKnownToo(t *testing.T) {
	src := "init=/bin/sh intel_iommu=on"
	want := "Boot configuration - backup parameters not carried, not known to ProxSave: init=/bin/sh"
	t.Run("bootloader unknown", func(t *testing.T) {
		log, _, warned := bootLog(t, nil, nil, bootTarget{kind: bootLoaderUnknown, reason: "r"}, src)
		if !warned || !strings.Contains(log, want) || !strings.Contains(log, "nothing written; kernel parameters from the backup: intel_iommu=on") {
			t.Fatalf("log:\n%s", log)
		}
	})
	t.Run("file unreadable", func(t *testing.T) {
		log, _, _ := bootLog(t, nil, nil, bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, src)
		if !strings.Contains(log, want) || !strings.Contains(log, "kernel parameters from the backup: intel_iommu=on") {
			t.Fatalf("log:\n%s", log)
		}
	})
	t.Run("GRUB value not recognized", func(t *testing.T) {
		log, _, _ := bootLog(t, map[string]string{"/etc/default/grub": "GRUB_CMDLINE_LINUX_DEFAULT=\"$X\"\n"}, nil, bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, src)
		if !strings.Contains(log, want) || !strings.Contains(log, "kernel parameters from the backup: intel_iommu=on") {
			t.Fatalf("log:\n%s", log)
		}
	})
	t.Run("grub.d drop-in", func(t *testing.T) {
		log, _, _ := bootLog(t, map[string]string{"/etc/default/grub": stockGrubDefault, "/etc/default/grub.d/x.cfg": "GRUB_CMDLINE_LINUX_DEFAULT=\"a\"\n"}, nil, bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, src)
		if !strings.Contains(log, want) || !strings.Contains(log, "kernel parameters from the backup: intel_iommu=on") {
			t.Fatalf("log:\n%s", log)
		}
	})
}

func TestBootMergeNoNotKnownLineForAnOrdinaryBackup(t *testing.T) {
	log, changed, _ := bootLog(t, map[string]string{"/etc/default/grub": stockGrubDefault}, nil,
		bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, "quiet intel_iommu=on iommu=pt vfio-pci.ids=10de:1b80")
	if !changed || strings.Contains(log, "not known to ProxSave") {
		t.Fatalf("changed=%v log:\n%s", changed, log)
	}
}

func TestBootLinesCarryNoRawControlCharacters(t *testing.T) {
	log, _, _ := bootLog(t, map[string]string{"/etc/default/grub": stockGrubDefault}, nil,
		bootTarget{kind: bootLoaderGRUB, file: "/etc/default/grub"}, "quiet\n\x1b[31mred x\x07 init=a\x1bb intel_iommu=on")
	for line := range strings.SplitSeq(strings.TrimRight(log, "\n"), "\n") {
		// Every line is one log record: a stray line feed would start a line without the time stamp.
		if !strings.HasPrefix(line, "[") {
			t.Fatalf("a line feed from the backup split a record: %q", line)
		}
		for _, r := range line {
			if r < 0x20 || r == 0x7f {
				t.Fatalf("raw control character %q in %q", r, line)
			}
		}
	}
}

// grub-mkconfig writes the parameters unquoted into grub.cfg, which GRUB reads as a
// script: a separator in a known parameter would start a GRUB command.
func TestKnownKernelParam_OnlyPlainCharacters(t *testing.T) {
	for _, c := range []string{";", "#", "'", "{", "}", "|", "&", "<", ">", "(", ")", "*", "?", "[", "]", "!", "~", "^", " ", "\t", "\n", "\"", "`", "$", "\\", "\x7f", "é"} {
		if knownKernelParam("iommu=pt" + c + "x") {
			t.Errorf("a token with %q is carried", c)
		}
	}
	for _, tok := range []string{
		"intel_iommu=on", "iommu=pt", "vfio-pci.ids=10de:1b80,10de:10f0", "console=ttyS0,115200n8", "isolcpus=2-3,6",
		"video=HDMI-A-1:1920x1080@60", "video=efifb:off", "pci=realloc=off", "pcie_acs_override=downstream,multifunction",
		"nvme_core.default_ps_max_latency_us=0", "kvm.ignore_msrs=1", "net.ifnames=0", "initcall_blacklist=sysfb_init",
		"nouveau.config=NvClkMode=15+x", "quiet",
	} {
		if !knownKernelParam(tok) {
			t.Errorf("%s is not carried", tok)
		}
	}
}

// A parameter this host already has is not reported, known or not.
func TestMergeKernelCmdline_ParameterTheTargetHasIsNotListed(t *testing.T) {
	got := mergeKernelCmdline("quiet mitigations=off init=/x", "quiet mitigations=off")
	if !reflect.DeepEqual(got.notKnown, []string{"init=/x"}) || got.merged != "quiet mitigations=off" {
		t.Fatalf("notKnown = %q, merged = %q", got.notKnown, got.merged)
	}
}

// A module family stops at the dot: another module whose name starts alike is not known.
func TestKnownKernelParam_FamiliesEndAtTheDot(t *testing.T) {
	for _, p := range bootKnownKernelParamPrefixes {
		if p == "vfio" {
			continue
		}
		if tok := strings.TrimSuffix(p, ".") + "x.y=1"; knownKernelParam(tok) {
			t.Errorf("%s is carried", tok)
		}
	}
}
