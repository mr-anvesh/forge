use std::process::Command;

#[test]
fn mutating_commands_require_explicit_live_opt_in() {
    for args in [
        &["contribute"][..],
        &["contribute", "--cpu", "4"][..],
        &["benchmark"][..],
        &["pool", "clear-missing", "unrelated"][..],
        &["vm", "qualify"][..],
        &["vm", "qualify", "/"][..],
        &["vm", "qualify", "--live"][..],
        &["vm", "qualify", "--live", "--fresh"][..],
        &["vm", "recover"][..],
        &["vm", "recover", "--clear-missing", "unrelated"][..],
    ] {
        let out = Command::new(env!("CARGO_BIN_EXE_forge"))
            .args(args)
            .env_clear()
            .env("PATH", "")
            .output()
            .unwrap();
        assert!(!out.status.success());
        assert!(
            String::from_utf8_lossy(&out.stderr).contains("forge vm qualify --live"),
            "{args:?}"
        );
    }
}
