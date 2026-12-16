//! Local control remains usable while the network worker is disconnected.
use super::Result;
use forge_agent::pool::Power;
use std::{
    io::{self, BufRead, BufReader, Read, Write},
    path::Path,
    sync::mpsc,
    thread,
    time::Duration,
};

pub struct Request {
    pub command: String,
    pub reply: mpsc::Sender<String>,
}

fn handle(mut stream: impl Read + Write, tx: &mpsc::Sender<Request>) -> io::Result<()> {
    let mut line = String::new();
    BufReader::new((&mut stream).take(64)).read_line(&mut line)?;
    let (reply, rx) = mpsc::channel();
    tx.send(Request {
        command: line.trim().to_owned(),
        reply,
    })
    .map_err(|_| io::ErrorKind::BrokenPipe)?;
    let result = rx
        .recv_timeout(Duration::from_secs(5))
        .map_err(|_| io::ErrorKind::TimedOut)?;
    writeln!(stream, "{result}")
}

pub fn send(dir: &Path, command: &str) -> Result<()> {
    let mut stream = platform::connect(dir)?;
    writeln!(stream, "{command}")?;
    let mut result = String::new();
    if BufReader::new(stream).read_line(&mut result)? == 0 {
        return Err("supervisor closed".into());
    }
    print!("{result}");
    Ok(())
}

pub use platform::{available_mib, listen, power};

#[cfg(unix)]
mod platform {
    use super::*;
    use std::{
        fs,
        os::unix::{
            fs::FileTypeExt,
            net::{UnixListener, UnixStream},
        },
    };
    pub struct Guard(std::path::PathBuf);
    impl Drop for Guard {
        fn drop(&mut self) {
            let _ = fs::remove_file(&self.0);
        }
    }

    fn timed(s: UnixStream) -> io::Result<UnixStream> {
        s.set_read_timeout(Some(Duration::from_secs(6)))?;
        s.set_write_timeout(Some(Duration::from_secs(6)))?;
        Ok(s)
    }
    pub fn connect(dir: &Path) -> io::Result<UnixStream> {
        timed(UnixStream::connect(dir.join("control.sock"))?)
    }
    pub fn listen(dir: &Path, tx: mpsc::Sender<Request>) -> io::Result<Guard> {
        // Caller has the exclusive supervisor lock and checked directory mode 0700.
        let path = dir.join("control.sock");
        if fs::symlink_metadata(&path).is_ok_and(|m| m.file_type().is_socket()) {
            fs::remove_file(&path)?
        }
        let listener = UnixListener::bind(&path)?;
        thread::spawn(move || {
            for s in listener.incoming().flatten() {
                if let Ok(s) = timed(s) {
                    let _ = handle(s, &tx);
                }
            }
        });
        Ok(Guard(path))
    }

    #[cfg(target_os = "macos")]
    pub fn available_mib() -> Option<u32> {
        let out = std::process::Command::new("/usr/bin/vm_stat")
            .output()
            .ok()?;
        let text = std::str::from_utf8(&out.stdout).ok()?;
        let page_size: u64 = text
            .lines()
            .next()?
            .split("page size of ")
            .nth(1)?
            .split_whitespace()
            .next()?
            .parse()
            .ok()?;
        let pages = |label: &str| -> Option<u64> {
            text.lines()
                .find_map(|line| line.strip_prefix(label))?
                .trim()
                .trim_end_matches('.')
                .parse()
                .ok()
        };
        let count =
            pages("Pages free:")? + pages("Pages inactive:")? + pages("Pages speculative:")?;
        Some((count * page_size / (1024 * 1024)) as u32)
    }

    #[cfg(not(target_os = "macos"))]
    pub fn available_mib() -> Option<u32> {
        let text = fs::read_to_string("/proc/meminfo").ok()?;
        let kb = text
            .lines()
            .find_map(|s| s.strip_prefix("MemAvailable:"))?
            .split_whitespace()
            .next()?
            .parse::<u64>()
            .ok()?;
        Some((kb / 1024) as u32)
    }

    #[cfg(target_os = "macos")]
    pub fn power() -> Power {
        let Ok(out) = std::process::Command::new("/usr/bin/pmset")
            .args(["-g", "batt"])
            .output()
        else {
            return Power::Unknown;
        };
        if !out.status.success() {
            return Power::Unknown;
        }
        let source = String::from_utf8_lossy(&out.stdout);
        if source.contains("'AC Power'") {
            Power::Ac
        } else if source.contains("'Battery Power'") {
            Power::Battery
        } else {
            Power::Unknown
        }
    }
    #[cfg(not(target_os = "macos"))]
    pub fn power() -> Power {
        let Ok(devices) = fs::read_dir("/sys/class/power_supply") else {
            return Power::Unknown;
        };
        let mut result = Power::Unknown;
        for d in devices.flatten() {
            if fs::read_to_string(d.path().join("type"))
                .is_ok_and(|s| matches!(s.trim(), "Mains" | "USB" | "USB_C" | "USB_PD"))
                && let Ok(value) = fs::read_to_string(d.path().join("online"))
            {
                match value.trim() {
                    "1" => return Power::Ac,
                    "0" => result = Power::Battery,
                    _ => (),
                }
            }
        }
        result
    }
}

#[cfg(windows)]
mod platform {
    use super::*;
    use std::{
        fs::{File, OpenOptions},
        os::windows::io::{AsRawHandle, FromRawHandle},
        ptr,
    };
    use windows_sys::Win32::{
        Foundation::{ERROR_PIPE_CONNECTED, INVALID_HANDLE_VALUE, LocalFree},
        Security::{
            Authorization::{
                ConvertStringSecurityDescriptorToSecurityDescriptorW, SDDL_REVISION_1,
            },
            SECURITY_ATTRIBUTES,
        },
        Storage::FileSystem::{
            FILE_FLAG_FIRST_PIPE_INSTANCE, FlushFileBuffers, PIPE_ACCESS_DUPLEX,
        },
        System::{
            Pipes::{ConnectNamedPipe, CreateNamedPipeW, PIPE_REJECT_REMOTE_CLIENTS},
            Power::{GetSystemPowerStatus, SYSTEM_POWER_STATUS},
        },
    };

    pub fn available_mib() -> Option<u32> {
        use windows_sys::Win32::System::SystemInformation::{GlobalMemoryStatusEx, MEMORYSTATUSEX};
        let mut info = MEMORYSTATUSEX {
            dwLength: std::mem::size_of::<MEMORYSTATUSEX>() as u32,
            ..Default::default()
        };
        (unsafe { GlobalMemoryStatusEx(&mut info) } != 0)
            .then_some((info.ullAvailPhys >> 20) as u32)
    }

    pub fn power() -> Power {
        let mut status = SYSTEM_POWER_STATUS::default();
        if unsafe { GetSystemPowerStatus(&mut status) } == 0 {
            return Power::Unknown;
        }
        match status.ACLineStatus {
            1 => Power::Ac,
            0 => Power::Battery,
            _ => Power::Unknown,
        }
    }

    fn name(dir: &Path) -> String {
        use std::hash::{DefaultHasher, Hash, Hasher};
        let mut h = DefaultHasher::new();
        dir.hash(&mut h);
        format!(r"\\.\pipe\forge-{:016x}", h.finish())
    }
    pub fn connect(dir: &Path) -> io::Result<File> {
        OpenOptions::new().read(true).write(true).open(name(dir))
    }

    fn pipe(name: &str) -> io::Result<File> {
        let wide = |s: &str| s.encode_utf16().chain([0]).collect::<Vec<_>>();
        let mut descriptor = ptr::null_mut();
        // Protected DACL restricts access to the creator/owner, no remote clients.
        unsafe {
            if ConvertStringSecurityDescriptorToSecurityDescriptorW(
                wide("D:P(A;;GA;;;OW)").as_ptr(),
                SDDL_REVISION_1,
                &mut descriptor,
                ptr::null_mut(),
            ) == 0
            {
                return Err(io::Error::last_os_error());
            }
            let sa = SECURITY_ATTRIBUTES {
                nLength: std::mem::size_of::<SECURITY_ATTRIBUTES>() as u32,
                lpSecurityDescriptor: descriptor,
                bInheritHandle: 0,
            };
            let h = CreateNamedPipeW(
                wide(name).as_ptr(),
                PIPE_ACCESS_DUPLEX | FILE_FLAG_FIRST_PIPE_INSTANCE,
                PIPE_REJECT_REMOTE_CLIENTS,
                1,
                4096,
                1024,
                0,
                &sa,
            );
            let err = io::Error::last_os_error();
            LocalFree(descriptor);
            if h == INVALID_HANDLE_VALUE {
                return Err(err);
            }
            Ok(File::from_raw_handle(h))
        }
    }
    pub fn listen(dir: &Path, tx: mpsc::Sender<Request>) -> io::Result<thread::JoinHandle<()>> {
        let name = name(dir);
        let mut file = pipe(&name)?;
        Ok(thread::spawn(move || {
            loop {
                let h = file.as_raw_handle();
                if unsafe { ConnectNamedPipe(h, ptr::null_mut()) } != 0
                    || io::Error::last_os_error().raw_os_error()
                        == Some(ERROR_PIPE_CONNECTED as i32)
                {
                    let _ = handle(&mut file, &tx);
                    unsafe {
                        FlushFileBuffers(h);
                    }
                }
                drop(file);
                let Ok(next) = pipe(&name) else { break };
                file = next;
            }
        }))
    }
}
