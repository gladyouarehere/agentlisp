;;;; Only bundled SBCL facilities are required. SB-GRAY is in the core.
#-sbcl (error "agentlisp requires SBCL with threads and Unix sockets")
(eval-when (:compile-toplevel :load-toplevel :execute)
  (dolist (module '(:sb-bsd-sockets :sb-posix :sb-introspect))
    (require module)))

(asdf:defsystem "agentlisp"
  :description "A local NDJSON bridge into a running SBCL image"
  :version "0.1.0"
  :depends-on ()
  :in-order-to ((asdf:test-op (asdf:test-op "agentlisp-test")))
  :serial t
  :components ((:module "lisp" :serial t
                :components ((:file "package") (:file "json") (:file "ringbuf")
                             (:file "eval") (:file "compile") (:file "introspect")
                             (:file "registry") (:file "protocol") (:file "server")))))
