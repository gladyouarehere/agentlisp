(asdf:defsystem "sample-app"
  :description "agentlisp end-to-end sample application"
  :components ((:file "sample-app"))
  :in-order-to ((asdf:test-op (asdf:load-op "sample-app")))
  ;; Resolve SAMPLE-APP at perform time: the .asd is read before the file
  ;; that creates the package has been loaded.
  :perform (asdf:test-op (op system)
             (declare (ignore op system))
             (assert (uiop:symbol-call :sample-app :self-test))))
