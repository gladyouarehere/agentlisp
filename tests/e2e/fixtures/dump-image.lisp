;;;; save-lisp-and-die dump fixture.
;;;; Starts a build-time server, gives the outside world a moment to talk to
;;;; it, then dumps an executable. *save-hooks* must stop the server and
;;;; unlink its registry files before the image is written. The dumped
;;;; image starts a fresh "runtime" server.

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
(sleep 1.5)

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
