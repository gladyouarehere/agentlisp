;;;; save-lisp-and-die dump fixture.
;;;; Starts a build-time server, waits for the test harness to confirm ping and
;;;; send a line on stdin, then dumps an executable while the server is still
;;;; running. *save-hooks* must stop the server and unlink its registry files
;;;; before the image is written. The dumped image starts a fresh "runtime" server.

(defparameter *dump-path*
  (or (sb-ext:posix-getenv "AL_DUMP_PATH") (error "AL_DUMP_PATH must be set")))

(agentlisp:start
 :name "buildtime"
 :description "Build-time server that must vanish from the dump"
 :socket-dir (or (sb-ext:posix-getenv "AGENTLISP_DIR")
                 (error "AGENTLISP_DIR must be set")))

(unless (agentlisp:running-p)
  (error "build-time server did not start"))

(format t "~&BUILD-TIME-READY~%")
(finish-output t)
(read-line *standard-input* nil nil)

(sb-ext:save-lisp-and-die
 *dump-path* :executable t :toplevel
 (lambda ()
   (agentlisp:start
    :name "runtime"
    :description "Dumped runtime server"
    :socket-dir (or (sb-ext:posix-getenv "AGENTLISP_DIR")
                    (error "AGENTLISP_DIR must be set")))
   (format t "~&RUNTIME-READY~%")
   (finish-output t)
   (agentlisp:wait)))
