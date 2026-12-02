(asdf:defsystem "agentlisp-test"
  :description "Cold-start tests for agentlisp; no external test framework"
  :depends-on ("agentlisp")
  :serial t
  :components ((:module "tests/lisp" :serial t
                :components ((:file "runner") (:file "test-json") (:file "test-ringbuf")
                             (:file "test-eval") (:file "test-compile")
                             (:file "test-introspect") (:file "test-protocol") (:file "test-server"))))
  :perform (asdf:test-op (op system)
             (declare (ignore op system))
             (uiop:symbol-call :agentlisp-test :run-all :exit nil)))
