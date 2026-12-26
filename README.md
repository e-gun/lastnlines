# lastnlines

tail the last N lines of a watched file

## Usage

```go
func main() {
	// depth=10 means only the most recent 10 lines are kept.
	ln, err := lastnlines.NewLNL("./test.txt", 10)
	if err != nil {
		log.Fatal(err)
	}

	defer ln.StopAndAwait() // clean up: stop tailer + await goroutine exit
	ln.Start()

	iter := 0
	for {
		iter++
		for _, line := range ln.Get() {
			fmt.Println(line)
			if strings.Contains(line, "stop_watching") {
				return
			}
		}
		time.Sleep(3 * time.Second)
	}
}
```

## API notes

| Method | Description |
|--------|-------------|
| `NewLNL(path, depth)` | Create a watcher. `depth=0` uses the default (1000 lines). |
| `Start()` | Begin reading new lines in a background goroutine. |
| `Stop()` | Signal the goroutine to stop (non-blocking). |
| `Await()` | Block until the goroutine has exited. |
| `StopAndAwait()` | Convenience: stops, awaits, and releases all resources. Safe to call multiple times; use via `defer`. |
| `Get()` / `GetFILO()` | All retained lines in file order (oldest first). Returns a safe copy. |
| `GetLIFO()` | All retained lines most-recent-first. Returns a safe copy. |
| `LastItem()` | Most recently seen line, or error if empty. |
| `SetDepth(n)` | Change the max retained lines at runtime. Negative values are clamped to the default. |
| `IsAlive()` | Whether the background goroutine is still running. |

## Design decisions

- **Default depth**: 1000 lines prevents unbounded memory growth when callers forget to set a limit.
- **Thread-safe reads**: all `Get*` and `LastItem` calls are synchronized with the background writer via a `RWMutex`. Returned slices are defensive copies safe to mutate.
- **Log rotation**: `ReOpen: true` means the tailer survives file truncation and log rotation transparently.
- **Resource cleanup**: always pair `Start()` with `defer StopAndAwait()` or explicitly call `Stop()` then `Await()`.
