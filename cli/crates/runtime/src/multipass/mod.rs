//! Small command boundary for exercising the adapter without a hypervisor.
use std::io;

pub struct Output {
    pub status: i32,
    pub stdout: Vec<u8>,
    pub stderr: Vec<u8>,
}

pub trait Executable {
    fn invoke(&mut self, args: &[&str]) -> io::Result<Output>;
}

pub fn inventory(command: &mut impl Executable) -> io::Result<Vec<u8>> {
    let output = command.invoke(&["list", "--format", "json"])?;
    if output.status != 0 {
        return Err(io::Error::other(format!(
            "multipass list exited {}",
            output.status
        )));
    }
    Ok(output.stdout)
}

pub mod fake {
    use super::*;
    use std::collections::VecDeque;

    #[derive(Default)]
    pub struct Scripted {
        pub replies: VecDeque<io::Result<Output>>,
        pub calls: Vec<Vec<String>>,
    }

    impl Executable for Scripted {
        fn invoke(&mut self, args: &[&str]) -> io::Result<Output> {
            self.calls
                .push(args.iter().map(|x| x.to_string()).collect());
            self.replies
                .pop_front()
                .expect("unexpected Multipass invocation")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn inventory_never_silently_treats_errors_as_an_empty_pool() {
        let mut cmd = fake::Scripted::default();
        cmd.replies.push_back(Ok(Output {
            status: 0,
            stdout: br#"{"list":[]}"#.to_vec(),
            stderr: vec![],
        }));
        cmd.replies.push_back(Ok(Output {
            status: 1,
            stdout: vec![],
            stderr: b"daemon unavailable".to_vec(),
        }));
        cmd.replies.push_back(Err(io::ErrorKind::TimedOut.into()));
        assert_eq!(inventory(&mut cmd).unwrap(), br#"{"list":[]}"#);
        assert!(inventory(&mut cmd).is_err());
        assert_eq!(
            inventory(&mut cmd).unwrap_err().kind(),
            io::ErrorKind::TimedOut
        );
        assert_eq!(cmd.calls[0], ["list", "--format", "json"]);
    }
}
