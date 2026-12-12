package framechannel

// DrainUntilClosed takes over the sole receive stream after its consumer stops.
// A bounded queue may have to make room for a final frame before Close can
// return. EOF alone does not prove the transport has released its resources.
func DrainUntilClosed(receive <-chan Frame, closed <-chan struct{}) {
	for {
		select {
		case <-closed:
			return
		case _, ok := <-receive:
			if !ok {
				<-closed
				return
			}
		}
	}
}

// CloseAndDrain is for an owner with no active reader. A running reader must
// hand off its existing stream to DrainUntilClosed instead of racing a second
// consumer for the last frames.
func CloseAndDrain(channel Channel) error {
	receive := channel.Recv()
	closed := make(chan struct{})
	var err error
	go func() {
		defer close(closed)
		err = channel.Close()
	}()
	DrainUntilClosed(receive, closed)
	return err
}
