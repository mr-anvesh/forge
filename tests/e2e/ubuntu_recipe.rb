# Offline only. Parse the real cloud-config and syntax-check all guest scripts.
# No provisioning, Docker daemon, downloads or Multipass invocation.
require "yaml"
require "tmpdir"
require "open3"

recipe = File.read(File.expand_path("../../images/ubuntu/runner.yaml", __dir__))
abort "missing cloud-config header" unless recipe.start_with?("#cloud-config\n")
config = YAML.safe_load(recipe)
files = config.fetch("write_files").to_h do |entry|
  name = entry.fetch("path")
  abort "non-executable #{name}" unless entry.fetch("permissions") == "0755"
  content = entry.fetch("content")
  _, err, status = Open3.capture3("bash", "-n", stdin_data: content)
  abort "#{name}: #{err}" unless status.success?
  [name, content]
end
abort "missing boot provisioner" unless config.fetch("runcmd") == [["/usr/local/sbin/forge-provision"]]
abort "missing SSH regeneration" unless config.fetch("ssh_deletekeys") && config.fetch("ssh_genkeytypes").include?("ed25519")
provision = files.fetch("/usr/local/sbin/forge-provision")
files.fetch("/usr/local/bin/forge-check")
abort "missing checksum validation" unless provision.include?("sha256sum --check -")
# Published release digests for actions/runner v2.339.0.
{
  "amd64" => ["x64", "f0838d46be1acab720e7d01fdb60ff7b3b5b6c763c3de9d045aadfcbbb4a1599"],
  "arm64" => ["arm64", "e129f0ffb318df105d5bfe077981e1e064fda500be5e9f115574f490d0e21429"]
}.each do |platform, (arch, sha)|
  abort "bad runner pin: #{platform}" unless provision.include?("#{platform}) arch=#{arch}; checksum=#{sha}")
end
abort "unexpected runner version" unless provision.include?("runner_version=2.339.0\n")

# Run only the marker fixture against a temporary guest tree and a stub
# Docker executable. The fixture must reject inherited state independently.
fixture = files.fetch("/usr/local/bin/forge-isolation-test")
Dir.mktmpdir do |tmp|
  File.write("#{tmp}/docker", <<~'BASH')
    #!/bin/bash
    case "$1 $2" in
      'volume ls') echo "${VOLUME:-}" ;;
      'image ls') echo "${IMAGE:-}" ;;
      'volume create'|'image inspect'|'build --network=none') exit 0 ;;
      *) exit 2 ;;
    esac
  BASH
  File.chmod(0755, "#{tmp}/docker")
  script = fixture.gsub("/home/runner", '"$ROOT"').gsub("/opt/actions-runner", '"$ROOT"')
                  .sub('$(id -un)', 'runner')
  check = lambda do |ok, env|
    stdout, stderr, status = Open3.capture3(
      {"ROOT" => tmp, "PATH" => "#{tmp}:/usr/bin:/bin", "VOLUME" => "", "IMAGE" => ""}.merge(env),
      "bash", "-s", stdin_data: script
    )
    abort "unexpected fixture result: #{stdout} #{stderr}" unless (status.success? && stdout.strip == "passed") == ok
  end
  check.call(false, {"VOLUME" => "forge-marker"})
  check.call(false, {"IMAGE" => "forge-isolation-test"})
  check.call(true, {})
  check.call(false, {})
end
puts "Ubuntu cloud-config, runner pins, guest shell syntax and offline isolation fixture passed"

# Run the embedded bootstrap against a fake service manager and listener.
# Never invoke the host service manager, chown, or write to /run.
launch = File.read(File.expand_path("../../cli/crates/runtime/src/multipass/launch.sh", __dir__))
Dir.mktmpdir do |tmp|
  Dir.mkdir("#{tmp}/bin")
  File.write("#{tmp}/chown", <<~'BASH')
    #!/bin/bash
    set -eu
    test "$1" = runner:runner
    test "$(LC_ALL=C ls -ld "$2" | cut -c1-10)" = "drwx------"
    test "$(LC_ALL=C ls -l "$3" | cut -c1-10)" = "-rw-------"
  BASH
  File.write("#{tmp}/systemd-run", <<~'BASH')
    #!/bin/bash
    set -eu
    [[ "$*" == *"--uid=runner --gid=runner"* ]]
    [[ "$*" == *"RuntimeMaxSec=60"* ]]
    [[ "$*" != *"cHJpdmF0ZQ=="* ]]
    while [[ "$1" != /bin/bash ]]; do shift; done
    exec "$@"
  BASH
  File.write("#{tmp}/bin/Runner.Listener", <<~'BASH')
    #!/bin/bash
    set -eu
    test "$*" = run
    test "$ACTIONS_RUNNER_INPUT_JITCONFIG" = "cHJpdmF0ZQ=="
    test ! -e forge-launch.*/config
    touch started
  BASH
  File.write("#{tmp}/systemctl", "#!/bin/bash\ntest -f started\n")
  %w[chown systemd-run systemctl bin/Runner.Listener].each { |f| File.chmod(0755, "#{tmp}/#{f}") }
  ["", "cHJpdmF0ZQ=="].each do |config|
    stdout, stderr, status = Open3.capture3(
      {"PATH" => "#{tmp}:/usr/bin:/bin"}, "bash", "-c",
      launch.sub("/run/forge-launch", "./forge-launch"), "forge-launch", "60",
      stdin_data: config, chdir: tmp
    )
    abort "bootstrap result" unless status.success? == !config.empty?
    abort "bootstrap output" unless stdout.empty? && stderr.empty?
    abort "bootstrap material retained" unless Dir.glob("#{tmp}/forge-launch.*").empty?
  end
end
puts "Runner bootstrap consumed private input and removed its temporary files"
