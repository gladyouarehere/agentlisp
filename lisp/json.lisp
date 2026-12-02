(in-package #:agentlisp)

;;; Wire values are strings, integers/doubles, vectors, string-keyed EQUAL
;;; tables, and three distinct literals. In particular, NIL is not a wire value.
(defun json-bool (value) (if value :true :false))
(defun json-array (&rest items) (coerce items 'simple-vector))

(defun json-object (&rest pairs)
  (let ((table (make-hash-table :test 'equal)))
    (loop for (key . rest) on pairs by #'cddr
          do (unless (and rest (stringp key))
               (error 'agentlisp-json-error :message "Expected string key/value pairs"))
             (setf (gethash key table) (first rest)))
    table))

(defconstant +json-max-bytes+ 4194304)
(defconstant +json-max-depth+ 64)
;; RFC 8259 §9 permits numeric limits. Bound the cost of bignum conversion
;; independently of the 4 MiB frame limit; exponents need no bignum at all.
(defconstant +json-max-mantissa-digits+ 4096)

(defun %json-fail (position message)
  (error 'agentlisp-json-error :message (format nil "~A at character ~D" message position)))

(defun %utf8-width (char)
  (let ((code (char-code char)))
    (cond ((< code #x80) 1) ((< code #x800) 2) ((< code #x10000) 3) (t 4))))

(defun %json-surrogate-p (code) (<= #xd800 code #xdfff))

(defun %json-digit (char)
  ;; DIGIT-CHAR-P on SBCL also accepts Unicode digits. JSON is ASCII here.
  (when (and char (char<= #\0 char #\9)) (- (char-code char) (char-code #\0))))

(defun %json-hex-digit (char)
  (cond ((%json-digit char))
        ((char<= #\a char #\f) (+ 10 (- (char-code char) (char-code #\a))))
        ((char<= #\A char #\F) (+ 10 (- (char-code char) (char-code #\A))))))

(defun %json-read-string (text start)
  (let ((pos (1+ start)) (end (length text)))
    (labels ((take ()
               (when (= pos end) (%json-fail pos "Unterminated string"))
               (char text (prog1 pos (incf pos))))
             (hex4 ()
               (loop with code = 0 repeat 4
                     for digit = (%json-hex-digit (take))
                     unless digit do (%json-fail (1- pos) "Invalid Unicode escape")
                     do (setf code (+ (* 16 code) digit)) finally (return code)))
             (unicode ()
               (let ((code (hex4)))
                 (cond ((<= #xd800 code #xdbff)
                        (unless (and (char= (take) #\\) (char= (take) #\u))
                          (%json-fail pos "Missing low surrogate"))
                        (let ((low (hex4)))
                          (unless (<= #xdc00 low #xdfff)
                            (%json-fail pos "Invalid low surrogate"))
                          (code-char (+ #x10000 (ash (- code #xd800) 10) (- low #xdc00)))))
                       ((%json-surrogate-p code) (%json-fail pos "Unpaired low surrogate"))
                       (t (code-char code)))))
             (escaped ()
               (case (take)
                 (#\" #\") (#\\ #\\) (#\/ #\/) (#\b #\Backspace) (#\f #\Page)
                 (#\n #\Newline) (#\r #\Return) (#\t #\Tab) (#\u (unicode))
                 (otherwise (%json-fail (1- pos) "Invalid string escape")))))
      (values
       (with-output-to-string (out)
         (loop for char = (take) until (char= char #\")
               do (cond ((char= char #\\) (write-char (escaped) out))
                        ((< (char-code char) 32) (%json-fail (1- pos) "Unescaped control character"))
                        ((%json-surrogate-p (char-code char)) (%json-fail (1- pos) "Raw surrogate"))
                        (t (write-char char out)))))
       pos))))

(defun %json-double (mantissa n-digits shift negative pos)
  ;; Convert an exact decimal, *once*, to binary64. Building a float a digit
  ;; at a time loses precision and may overflow before the exponent is applied.
  (let ((value (cond ((zerop mantissa) 0d0)
                     ((> shift 308) (%json-fail pos "Number exceeds double-float range"))
                     ((< (+ n-digits shift) -324) 0d0)
                     (t (sb-int:with-float-traps-masked (:overflow :underflow :inexact)
                          (float (* mantissa (expt 10 shift)) 1d0))))))
    (when (sb-ext:float-infinity-p value) (%json-fail pos "Number exceeds double-float range"))
    (if negative (- value) value)))

(defun %json-read-number (text start)
  (let* ((end (length text)) (negative (char= #\- (char text start)))
         (pos (if negative (1+ start) start)) (mantissa 0) (n-digits 0)
         (fractional-digits 0) (exponent 0) (floatp nil))
    (labels ((peek () (when (< pos end) (char text pos)))
             (digit () (%json-digit (peek)))
             (consume-digit ()
               (when (> (incf n-digits) +json-max-mantissa-digits+)
                 (%json-fail pos "Number has too many mantissa digits"))
               (setf mantissa (+ (* mantissa 10) (digit))) (incf pos))
             (require-digit () (unless (digit) (%json-fail pos "Expected decimal digit"))))
      (require-digit)
      (if (zerop (digit))
          (progn (consume-digit) (when (digit) (%json-fail pos "Leading zero")))
          (loop while (digit) do (consume-digit)))
      (when (eql (peek) #\.)
        (setf floatp t) (incf pos) (require-digit)
        (loop while (digit) do (consume-digit) (incf fractional-digits)))
      (when (member (peek) '(#\e #\E))
        (setf floatp t) (incf pos)
        (let ((minus (eql (peek) #\-)))
          (when (member (peek) '(#\- #\+)) (incf pos))
          (require-digit)
          ;; Past this magnitude the result necessarily overflows or rounds to zero.
          (loop for d = (digit) while d do
            (setf exponent (min (+ +json-max-mantissa-digits+ 400) (+ (* exponent 10) d)))
            (incf pos))
          (when minus (setf exponent (- exponent)))))
      (values (if floatp
                  (%json-double mantissa n-digits (- exponent fractional-digits) negative start)
                  (if negative (- mantissa) mantissa))
              pos))))

(defun json-decode (text &key (max-depth +json-max-depth+))
  "Decode one complete JSON value, with no reader or interning. Later duplicate
object keys replace earlier ones. Integer tokens stay exact; decimal/exponent
tokens become binary64. Limit frames to 4 MiB and mantissas to 4096 digits."
  (check-type text string)
  (check-type max-depth (integer 0 *))
  (let ((pos 0) (end (length text)))
    (when (or (> end +json-max-bytes+)
              (and (> (* end 4) +json-max-bytes+)
                   (loop for char across text sum (%utf8-width char) into bytes
                         thereis (> bytes +json-max-bytes+))))
      (%json-fail 0 "JSON exceeds the 4 MiB limit"))
    (labels ((peek () (when (< pos end) (char text pos)))
             (eat (char) (when (eql (peek) char) (incf pos) t))
             (expect (char) (unless (eat char) (%json-fail pos (format nil "Expected '~C'" char))))
             (space () (loop while (member (peek) '(#\Space #\Tab #\Return #\Newline)) do (incf pos)))
             (literal (word value)
               (let ((after (+ pos (length word))))
                 (unless (and (<= after end) (string= text word :start1 pos :end1 after))
                   (%json-fail pos "Invalid literal"))
                 (setf pos after) value))
             (token (parser)
               (multiple-value-bind (value after) (funcall parser text pos)
                 (setf pos after) value))
             (array-value (depth)
               (incf pos) (space)
               (if (eat #\]) #()
                   (let ((items (make-array 8 :adjustable t :fill-pointer 0)))
                     (loop do (vector-push-extend (value depth) items) (space)
                           until (eat #\]) do (expect #\,))
                     items)))
             (object-value (depth)
               (incf pos) (space)
               (let ((table (json-object)))
                 (unless (eat #\})
                   (loop do (space)
                            (unless (eql (peek) #\") (%json-fail pos "Expected quoted object key"))
                            (let ((key (token #'%json-read-string)))
                              (space) (expect #\:) (setf (gethash key table) (value depth)))
                            (space)
                         until (eat #\}) do (expect #\,)))
                 table))
             (value (depth)
               (space)
               (let ((c (peek)))
                 (when (and (member c '(#\{ #\[)) (>= depth max-depth))
                   (%json-fail pos "Maximum JSON nesting depth exceeded"))
                 (cond ((eql c #\") (token #'%json-read-string))
                       ((eql c #\{) (object-value (1+ depth)))
                       ((eql c #\[) (array-value (1+ depth)))
                       ((eql c #\t) (literal "true" :true))
                       ((eql c #\f) (literal "false" :false))
                       ((eql c #\n) (literal "null" :null))
                       ((or (eql c #\-) (%json-digit c)) (token #'%json-read-number))
                       (t (%json-fail pos "Expected JSON value"))))))
      (prog1 (value 0)
        (space) (unless (= pos end) (%json-fail pos "Trailing input"))))))

(defun %json-write-string (string out)
  (write-char #\" out)
  (loop for char across string do
    (case char
      (#\" (write-string "\\\"" out)) (#\\ (write-string "\\\\" out))
      (#\Backspace (write-string "\\b" out)) (#\Page (write-string "\\f" out))
      (#\Newline (write-string "\\n" out)) (#\Return (write-string "\\r" out))
      (#\Tab (write-string "\\t" out))
      (otherwise
       (cond ((< (char-code char) 32) (format out "\\u~4,'0X" (char-code char)))
             ((%json-surrogate-p (char-code char))
              (error 'agentlisp-json-error :message "Cannot encode a surrogate as UTF-8"))
             (t (write-char char out))))))
  (write-char #\" out))

(defun json-encode-to-stream (value stream)
  "Write one compact JSON value (no framing newline) to a character stream."
  (labels ((emit (v depth)
             (typecase v
               (string (%json-write-string v stream))
               ((or vector hash-table)
                ;; This also bounds recursion on circular Lisp objects.
                (when (>= depth +json-max-depth+)
                  (error 'agentlisp-json-error :message "Maximum JSON nesting depth exceeded"))
                (cond ((vectorp v)
                       (write-char #\[ stream)
                       (loop for elem across v for i from 0 do
                         (unless (zerop i) (write-char #\, stream)) (emit elem (1+ depth)))
                       (write-char #\] stream))
                      (t
                       (let ((keys (loop for key being the hash-keys of v
                                         unless (stringp key) do
                                           (error 'agentlisp-json-error :message "Non-string object key")
                                         collect key)))
                         (write-char #\{ stream)
                         (loop for key in (sort keys #'string<) for i from 0 do
                           (unless (zerop i) (write-char #\, stream))
                           (%json-write-string key stream) (write-char #\: stream)
                           (emit (gethash key v) (1+ depth)))
                         (write-char #\} stream)))))
               (integer (write v :stream stream :base 10 :radix nil :pretty nil :readably nil))
               (float
                (when (or (sb-ext:float-nan-p v) (sb-ext:float-infinity-p v))
                  (error 'agentlisp-json-error :message "Non-finite float has no JSON representation"))
                ;; SBCL's shortest round-tripping decimal, with E (not D/F/S)
                ;; when an exponent is required, independent of host bindings.
                (let ((*read-default-float-format* 'double-float))
                  (write (float v 1d0) :stream stream :base 10 :radix nil :pretty nil :readably nil)))
               (otherwise
                (case v
                  ((t :true) (write-string "true" stream)) (:false (write-string "false" stream))
                  (:null (write-string "null" stream))
                  (otherwise (error 'agentlisp-json-error :message "Not a JSON value")))))))
    (emit value 0)
    value))

(defun json-encode (value)
  (with-output-to-string (out) (json-encode-to-stream value out)))
