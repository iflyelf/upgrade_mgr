package systemdunit

import (
	"strings"
	"testing"
)

func TestEnsureAddsAndUpdates(t *testing.T) {
	old := `# custom header
[Unit]
Description=My Agent
StartLimitIntervalSec=10

[Service]
ExecStart=/usr/local/bin/upgrade-agent run
Environment=HTTP_PROXY=http://proxy:3128
StartLimitBurst=5
LimitNOFILE=1024
`
	got := Ensure(old, Defaults())

	for _, want := range []string{
		"StartLimitIntervalSec=0",
		"StartLimitBurst=0",
		"TasksMax=infinity",
		"LimitCORE=infinity",
		"LimitNOFILE=infinity",
		"LimitNPROC=infinity",
		"Environment=HTTP_PROXY=http://proxy:3128",
		"ExecStart=/usr/local/bin/upgrade-agent run",
		"# custom header",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Ensure 结果缺少 %q:\n%s", want, got)
		}
	}

	// StartLimit* 必须只在 [Unit] 出现一次（旧模板曾写在 [Service]）。
	for _, key := range []string{"StartLimitIntervalSec=", "StartLimitBurst="} {
		if n := strings.Count(got, key); n != 1 {
			t.Errorf("%s 出现 %d 次，应在 [Unit] 中唯一存在:\n%s", key, n, got)
		}
	}
	unit := got[strings.Index(got, "[Unit]"):strings.Index(got, "[Service]")]
	service := got[strings.Index(got, "[Service]"):]
	if !strings.Contains(unit, "StartLimitIntervalSec=0") || !strings.Contains(unit, "StartLimitBurst=0") {
		t.Errorf("StartLimit 未写入 [Unit]:\n%s", got)
	}
	if strings.Contains(service, "StartLimit") {
		t.Errorf("[Service] 仍残留 StartLimit:\n%s", got)
	}

	// 幂等：再次 Ensure 不应继续变化。
	if again := Ensure(got, Defaults()); again != got {
		t.Errorf("Ensure 非幂等:\n--- first ---\n%s\n--- second ---\n%s", got, again)
	}
}

func TestEnsureMissingSections(t *testing.T) {
	got := Ensure("[Service]\nExecStart=/x\n", Defaults())
	for _, want := range []string{
		"[Unit]", "StartLimitIntervalSec=0", "[Service]", "TasksMax=infinity",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少 %q:\n%s", want, got)
		}
	}
}
