(in-package #:agentlisp)

;;; These operations run in the caller's RUN-WITH-GUARD. Do not start a
;;; second timeout, dispatch to another thread, or redirect the guard's IO.

(defun operation-failure (code message result)
  (error 'agentlisp-protocol-error :code code :message message :result result))

(defun compiler-message (condition)
  (handler-case
      (guard-output-string (lambda (s) (princ condition s)) :limit 4096)
    (error () "Condition with an unreadable diagnostic")))

(defun call-with-compiler-diagnostics (result thunk &key file include-notes
                                                      (error-code "COMPILE_ERROR"))
  (let ((entries (make-array 4 :adjustable t :fill-pointer 0))
        (budget 131072))
    (setf (gethash "diagnostics" result) entries
          *guard-partial-result* result)
    (labels ((record (condition severity)
               ;; Bound the aggregate too: a warning per form in a large
               ;; source file must not create an unbounded response.
               (if (minusp budget)
                   (setf (gethash "truncated" result) :true)
                   (let* ((message (compiler-message condition))
                          (source (or file (when *compile-file-truename*
                                             (namestring *compile-file-truename*))))
                          (entry (json-object "severity" severity "message" message)))
                     (when source (setf (gethash "file" entry) source))
                     (decf budget (+ 64 (length message) (length source)))
                     (vector-push-extend entry entries)))))
      (handler-bind
          ((sb-ext:compiler-note (lambda (c) (when include-notes (record c "note"))))
           (warning (lambda (c) (record c (if (typep c 'style-warning) "style-warning" "warning"))))
           ;; These are notifications, not unhandled Lisp ERRORs. SBCL needs
           ;; control back to set COMPILE-FILE's warnings-p/failure-p flags.
           ((or sb-c:compiler-error sb-c:fatal-compiler-error) (lambda (c) (record c "error")))
           ((and serious-condition (not sb-ext:timeout) (not agentlisp-protocol-error))
             (lambda (c)
               (record c "error")
               (operation-failure error-code (compiler-message c) result))))
        (funcall thunk)))
    result))

(defun remove-temp-entry (function pathname)
  (handler-case (funcall function (sb-ext:native-namestring pathname))
    (sb-posix:syscall-error (e)
      (unless (= (sb-posix:syscall-errno e) sb-posix:enoent) (error e)))))

(defun call-with-temp-fasl (function)
  "Reserve a private 0700 directory atomically. Only delete our own file."
  (let ((template (sb-ext:native-namestring
                   (merge-pathnames "agentlisp-fasl-XXXXXX" (truename (uiop:temporary-directory))))))
    ;; Do not allow a deadline between allocation and installing the cleanup,
    ;; or partway through cleanup. Compilation and LOAD remain interruptible.
    (sb-sys:without-interrupts
      (let* ((name (sb-posix:mkdtemp template))
             (directory (sb-ext:parse-native-namestring name nil #P"/" :as-directory t))
             (fasl (merge-pathnames "output.fasl" directory)))
        (unwind-protect
             (sb-sys:with-local-interrupts (funcall function fasl))
          (unwind-protect (remove-temp-entry #'sb-posix:unlink fasl)
            (remove-temp-entry #'sb-posix:rmdir directory)))))))

(defun compile-source-op (path load-p force include-notes)
  (unless (and (stringp path) (plusp (length path)) (char= (char path 0) #\/)
               (not (find (code-char 0) path)))
    (rpc-fail "INVALID_PARAMS" "path must be an absolute file name"))
  (let ((source (sb-ext:parse-native-namestring path))
        (result (json-object "path" path "compiled" :false "loaded" :false
                             "warnings_p" :false "failure_p" :true)))
    (call-with-compiler-diagnostics
     result
     (lambda ()
       (unless (uiop:file-exists-p source)
         (operation-failure "COMPILE_ERROR" (format nil "File not found: ~A" path) result))
       (call-with-temp-fasl
        (lambda (fasl)
          (multiple-value-bind (output warnings-p failure-p)
              ;; A dispatch hook may run this inside an existing ASDF
              ;; compilation unit. Give COMPILE-FILE its own unit so SBCL
              ;; emits deferred diagnostics and computes both flags *here*,
              ;; not after we've replied or decided whether to load the FASL.
              (let ((sb-c::*compilation-unit* nil))
                (compile-file source :output-file fasl :verbose nil :print nil :emit-cfasl nil))
            (setf (gethash "compiled" result) (json-bool output)
                  (gethash "warnings_p" result) (json-bool warnings-p)
                  (gethash "failure_p" result) (json-bool failure-p))
            (when (or (not output) (and failure-p (not (and load-p force))))
              (operation-failure "COMPILE_ERROR" (format nil "Compilation failed: ~A" path) result))
            (when load-p
              (load output :verbose nil :print nil)
              (setf (gethash "loaded" result) :true))))))
     :file path :include-notes include-notes)))

(defun compile-file-op (path &key include-notes)
  (compile-source-op path nil nil include-notes))

(defun load-file-op (path &key force include-notes)
  (compile-source-op path t force include-notes))

(defun system-operation (system callback result system-function &key test-p)
  (unless (or (null system) (stringp system)) (rpc-fail "INVALID_PARAMS" "system must be a string"))
  (call-with-compiler-diagnostics
   result
   (lambda ()
     (flet ((run ()
              (cond ((plusp (length system))
                     (let ((found (asdf:find-system system nil)))
                       (unless found
                         (operation-failure "UNKNOWN_SYSTEM" (format nil "Unknown ASDF system: ~A" system) result))
                       (funcall system-function found)))
                    (callback (funcall callback))
                    (t (operation-failure "INVALID_PARAMS" "No system or host callback was provided" result)))))
       (if test-p
           ;; Normal completion, including NIL or zero values, means pass.
           ;; Frameworks should signal an error to indicate a failed test.
           (setf (gethash "values" result) (format-guard-values (multiple-value-list (run)))
                 (gethash "passed" result) :true)
           (run))))
   :error-code (if test-p "EVAL_ERROR" "COMPILE_ERROR")))

(defun reload-system-op (&key system force reload-fn)
  (system-operation system reload-fn (json-object "system" (or system ""))
                    (lambda (s) (asdf:load-system s :force force))))

(defun test-op (&key system test-fn)
  (system-operation system test-fn
                    (json-object "system" (or system "") "passed" :false "values" #())
                    #'asdf:test-system :test-p t))
